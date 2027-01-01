import * as actions from "./action-events.js";
import { createHash } from "node:crypto";
import { afterEach, beforeEach, expect, it, vi } from "vite-plus/test";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/svelte";
import App from "./App.svelte";
import { snapshotEnvelope } from "./snapshot-test-fixtures.js";
import { parseQuery } from "./query.js";
import { VerifiedUploadChannel } from "./upload.js";
import * as rendition from "./renditionText.js";
import type { SnapshotRow } from "./snapshots.js";
import type { Node } from "./generated/docbank.js";
import { settle } from "./test-settle.js";

vi.mock("./renditionText.js", () => ({
  resolveRenditionText: vi.fn(),
  readVerifiedRenditionText: vi.fn(),
}));

const vaultID = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa";
const baseVersion = "11111111-1111-4111-8111-111111111111";
const rerankedVersion = "22222222-2222-4222-8222-222222222222";
const tagID = "33333333-3333-4333-8333-333333333333";
const localOff = {
  active: false,
  provider: "",
  download_bytes: 290_000_000,
  restart_required: false,
};
const localSaved = { ...localOff, download_bytes: 0, restart_required: true };
const localPlan = {
  fingerprint: "f".repeat(64),
  server: "local",
  flow: [],
  download_bytes: 290_000_000,
};

afterEach(() => {
  cleanup();
  localStorage.clear();
  history.replaceState(null, "", "/");
  vi.unstubAllGlobals();
  vi.clearAllMocks();
  vi.restoreAllMocks();
});

const readyText: rendition.ReadyRenditionText = {
  state: "ready",
  profile: {
    name: "private",
    configuration: "configured",
    fingerprint: "b".repeat(64),
  },
  generationID: "c".repeat(64),
  attachmentID: "d".repeat(64),
  buildID: "e".repeat(64),
  artifact: {
    id: "synthetic-text",
    sha256: "f".repeat(64),
    size: 100,
    mediaType: "text/markdown; charset=utf-8",
  },
};

beforeEach(() => {
  // The daemon's shape for a processed version with no readable text.
  vi.mocked(rendition.resolveRenditionText).mockResolvedValue({
    state: "verified_empty",
    profile: {
      name: "",
      configuration: "configured",
      fingerprint: "b".repeat(64),
    },
    generationID: "",
    attachmentID: "",
    buildID: "",
  });
  vi.mocked(rendition.readVerifiedRenditionText).mockResolvedValue("");
});

function node(id: number, name: string, version: string) {
  return {
    id,
    parent_id: 1,
    name,
    kind: "file",
    current_version_id: version,
    blob_hash: String.fromCharCode(96 + id).repeat(64),
    size: 32,
    mime_type: "text/plain",
    revision: 1,
    created_at: "2026-09-21T00:00:00Z",
    modified_at: "2026-09-21T00:00:00Z",
    path: `/${name}`,
  };
}

function result(file: ReturnType<typeof node>, rank: number, excerpt: string) {
  return {
    vault_uid: vaultID,
    node_id: file.id,
    content_version_id: file.current_version_id,
    rank,
    score: 1 / rank,
    path: file.path,
    excerpt,
    lexical_rank: rank,
    evidence: [{ kind: "content_blob" }],
  };
}

function report(
  mode: "lexical" | "hybrid",
  results: unknown[],
  reranking?: unknown,
  degradations: string[] = [],
) {
  return {
    requested_mode: mode,
    actual_mode: mode,
    coverage: {
      binding_required: mode === "hybrid",
      scoped_documents: 2,
      complete_documents: 2,
      state: "complete",
    },
    degradations,
    results,
    truncated: false,
    trace: [],
    ...(reranking === undefined ? {} : { reranking }),
  };
}

// A configured processing profile that searches by meaning, without and with a reranker.
const embeddingProfile = {
  name: "private",
  fingerprint: "a".repeat(64),
  rendition: true,
  embedding_bindings: ["embed"],
  reranking_available: false,
};
const rerankingProfile = { ...embeddingProfile, reranking_available: true };

// The names-and-text listing's answer when each file matches by name.
const nameHits = (...files: (ReturnType<typeof node> | Node)[]) => ({
  hits: files.map((file) => ({ node: file, path: file.path, match: "name" })),
  limit: 1000,
  truncated: false,
});

const rerankedReport = (file: ReturnType<typeof node>, excerpt: string) =>
  report("hybrid", [result(file, 1, excerpt)], {
    outcome: "applied",
    candidate_count: 1,
  });

interface HarnessOptions {
  profiles: unknown[];
  profilesStatus?: number;
  profilesPending?: boolean;
  files: (ReturnType<typeof node> | Node)[];
  baseReport: unknown;
  baseSearchStatus?: number;
  baseSearchProblem?: unknown;
  legacySearchStatus?: number;
  legacyFailureAfter?: number;
  legacyFailurePending?: boolean;
  basePending?: boolean;
  legacyPending?: boolean;
  childrenPending?: boolean;
  rerankReport?: unknown;
  rerankPending?: boolean;
  // A pending rerank rejects on abort, as fetch does, instead of resolving later.
  rerankAbortable?: boolean;
  rerankNode?: ReturnType<typeof node>;
  nodeFailure?: { id: number; status: number };
  tagSearch?: unknown;
  snapshotRows?: SnapshotRow[];
  localText?: {
    status: () => unknown;
    plan?: () => unknown;
    apply?: () => Promise<Response>;
    restart?: () => Response;
    enabled?: () => Response;
  };
}

function installHarness(options: HarnessOptions) {
  history.replaceState(null, "", "/#web_session=short-lived&web_upload_secret=proof");
  const root = {
    id: 1,
    name: "",
    kind: "dir",
    size: 0,
    revision: 1,
    created_at: "2026-09-21T00:00:00Z",
    modified_at: "2026-09-21T00:00:00Z",
    path: "/",
  };
  const postBodies: Record<string, unknown>[] = [];
  const highlightQueries: Record<string, unknown>[] = [];
  const searchHighlightQueries: string[] = [];
  const misses: Record<string, unknown>[] = [];
  let rerankResolve: ((response: Response) => void) | undefined;
  let baseResolve: ((response: Response) => void) | undefined;
  let profilesResolve: ((response: Response) => void) | undefined;
  let legacyResolve: ((response: Response) => void) | undefined;
  let legacyFailureResolve: ((response: Response) => void) | undefined;
  let childrenResolve: ((response: Response) => void) | undefined;
  const basePending = new Promise<Response>((resolve) => {
    baseResolve = resolve;
  });
  const profilesPending = new Promise<Response>((resolve) => {
    profilesResolve = resolve;
  });
  const legacyPending = new Promise<Response>((resolve) => {
    legacyResolve = resolve;
  });
  const legacyFailurePending = new Promise<Response>((resolve) => {
    legacyFailureResolve = resolve;
  });
  const childrenPending = new Promise<Response>((resolve) => {
    childrenResolve = resolve;
  });
  let baseCalls = 0;
  let legacyCalls = 0;
  const localSetups: unknown[] = [];
  const restarts: unknown[] = [];
  const localSwitches: unknown[] = [];
  const nodeCalls = new Map<number, number>();
  const rerankPending = new Promise<Response>((resolve) => {
    rerankResolve = resolve;
  });
  const fetchMock = vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init) => {
    const url = String(input);
    const method = init?.method ?? "GET";
    if (url === "/api/v1/miss-log" && method === "POST") {
      misses.push(JSON.parse(String(init?.body)));
      return new Response(null, { status: 204 });
    }
    if (url === "/api/v1/path?path=%2F") return Response.json(root);
    if (url.startsWith("/api/v1/nodes/1/children?limit=1000&offset=0")) {
      return Response.json({
        directory: root,
        items: options.files,
        total: options.files.length,
        limit: 1000,
        offset: 0,
      });
    }
    if (url.startsWith("/api/v1/nodes/3/children?limit=1000&offset=0")) {
      if (options.childrenPending) return childrenPending;
      return Response.json({
        directory: options.files.find((file) => file.id === 3) ?? root,
        items: [],
        total: 0,
        limit: 1000,
        offset: 0,
      });
    }
    if (url === "/api/v1/tags?limit=1000&offset=0") {
      return Response.json({
        items: [{ id: tagID, name: "reviewed", revision: 1, assignment_count: 1 }],
        total: 1,
        limit: 1000,
        offset: 0,
      });
    }
    if (url === `/api/v1/tags/${tagID}/nodes?limit=1000&offset=0&live_only=true`) {
      return Response.json({
        items: options.files.map((file) => ({ node: file, path: file.path })),
        total: options.files.length,
        limit: 1000,
        offset: 0,
        omitted_trashed: 0,
      });
    }
    if (url === "/api/v1/workspace/queries") {
      const body = JSON.parse(String(init?.body));
      return Response.json(
        await snapshotEnvelope(parseQuery(JSON.stringify(body.query)), options.snapshotRows ?? [], {
          page_size: body.page_size,
          facets: (body.facets ?? []).map((dimension: string) => ({
            dimension,
            available: true,
            total: options.snapshotRows?.length ?? 0,
            missing: 0,
            other: 0,
            values: [],
          })),
        }),
      );
    }
    if (url === "/api/v1/queries/parse")
      return Response.json({
        query: JSON.parse(String(init?.body)),
        query_fingerprint: `sha256:${createHash("sha256").update(String(init?.body)).digest("hex")}`,
        dependencies: [],
      });
    if (url.startsWith("/api/v1/search/highlights?")) {
      const q = new URL(url, "https://example.com").searchParams.get("q") ?? "";
      searchHighlightQueries.push(q);
      // The real endpoint answers from the search analyzer; this stands in for
      // its quoted-phrase and plain-word terms.
      return Response.json({
        terms: [...q.matchAll(/"([^"]+)"|(\S+)/g)].map((match) => match[1] ?? match[2]),
      });
    }
    if (url === "/api/v1/queries/highlights") {
      const query = JSON.parse(String(init?.body)) as Record<string, unknown>;
      highlightQueries.push(query);
      return Response.json({
        query_fingerprint: `sha256:${createHash("sha256").update(String(init?.body)).digest("hex")}`,
        dependencies: [],
        terms: String(query.text ?? "")
          .trim()
          .split(/\s+/)
          .filter(Boolean),
      });
    }
    if (url === "/api/v1/processing/profiles") {
      if (options.profilesPending) return profilesPending;
      return options.profilesStatus
        ? new Response("profile failure", { status: options.profilesStatus })
        : Response.json(options.profiles);
    }
    const nodeMatch = url.match(/^\/api\/v1\/nodes\/(\d+)$/);
    if (nodeMatch) {
      const id = Number(nodeMatch[1]);
      if (id === options.nodeFailure?.id)
        return new Response("node failure", {
          status: options.nodeFailure.status,
        });
      const calls = nodeCalls.get(id) ?? 0;
      nodeCalls.set(id, calls + 1);
      const file = options.files.find((item) => item.id === id);
      const current = options.rerankNode?.id === id && calls > 0 ? options.rerankNode : file;
      return current ? Response.json(current) : new Response("", { status: 404 });
    }
    if (url === "/api/v1/search" && method === "POST") {
      const body = JSON.parse(String(init?.body ?? "{}")) as Record<string, unknown>;
      postBodies.push(body);
      if (options.baseSearchProblem)
        return Response.json(options.baseSearchProblem, {
          status: 409,
          headers: { "Content-Type": "application/problem+json" },
        });
      if (options.baseSearchStatus)
        return new Response("search failure", {
          status: options.baseSearchStatus,
        });
      if (body.rerank) {
        if (options.rerankPending && options.rerankAbortable)
          return new Promise<Response>((_, reject) =>
            init?.signal?.addEventListener("abort", () =>
              reject(new DOMException("Aborted", "AbortError")),
            ),
          );
        if (options.rerankPending) return rerankPending.then((response) => response.clone());
        return Response.json(options.rerankReport ?? options.baseReport);
      }
      baseCalls += 1;
      if (options.basePending && baseCalls === 1) return basePending;
      return Response.json(options.baseReport);
    }
    if (url.startsWith("/api/v1/search?") && method === "GET") {
      legacyCalls += 1;
      if (options.legacyFailureAfter !== undefined && legacyCalls > options.legacyFailureAfter) {
        if (options.legacyFailurePending) return legacyFailurePending;
        return new Response("legacy search failure", { status: 500 });
      }
      if (options.legacyPending && legacyCalls === 1) return legacyPending;
      if (options.legacySearchStatus)
        return new Response("legacy search failure", {
          status: options.legacySearchStatus,
        });
      return Response.json(
        options.tagSearch ?? {
          hits: [],
          limit: 1000,
          truncated: false,
          tag_id: new URL(url, "https://example.com").searchParams.get("tag_id") ?? undefined,
        },
      );
    }
    if (options.localText && url === "/api/v1/processing/local/status") {
      const status = await options.localText.status();
      return status instanceof Response ? status : Response.json(status);
    }
    if (options.localText && url === "/api/v1/processing/local/plans")
      return Response.json(await (options.localText.plan?.() ?? localPlan));
    if (options.localText && url === "/api/v1/processing/local/setup") {
      localSetups.push(JSON.parse(String(init?.body)));
      return options.localText.apply?.() ?? Response.json(localPlan);
    }
    if (options.localText && url === "/api/v1/processing/local/enabled") {
      localSwitches.push(JSON.parse(String(init?.body)));
      return options.localText.enabled?.() ?? Response.json({ restart_required: true });
    }
    if (options.localText && url === "/api/v1/settings/restart") {
      restarts.push(JSON.parse(String(init?.body)));
      return options.localText.restart?.() ?? Response.json({ open_window: true }, { status: 202 });
    }
    if (url.startsWith("/api/v1/audit/status?"))
      return Response.json({ enabled: false, scopes: [] });
    if (url.startsWith("/api/v1/nodes/") && url.includes("/tags?"))
      return Response.json({ items: [], total: 0, limit: 1000, offset: 0 });
    throw new Error(`unexpected request: ${method} ${url}`);
  });
  return {
    fetchMock,
    misses,
    postBodies,
    highlightQueries,
    searchHighlightQueries,
    resolveRerank: (response: Response) => rerankResolve?.(response),
    resolveBase: (response: Response) => baseResolve?.(response),
    resolveProfiles: (response: Response) => profilesResolve?.(response),
    resolveLegacy: (response: Response) => legacyResolve?.(response),
    resolveLegacyFailure: (response: Response) => legacyFailureResolve?.(response),
    resolveChildren: (response: Response) => childrenResolve?.(response),
    legacyCalls: () => legacyCalls,
    localSetups,
    restarts,
    localSwitches,
  };
}

it("switches the top bar between plain words and query syntax", async () => {
  installHarness({
    profiles: [],
    files: [],
    baseReport: report("lexical", []),
  });
  render(App);
  const input = await screen.findByRole("searchbox", {
    name: "Search documents",
  });
  expect(input.getAttribute("placeholder")).toBe("Search names and text");
  await fireEvent.click(screen.getByRole("combobox", { name: "Search syntax: Plain words" }));
  await fireEvent.click(screen.getByRole("option", { name: "Query syntax" }));
  expect(input.getAttribute("placeholder")).toBe("name:invoice AND tag:urgent");
});

const searchBox = () => screen.getByRole("searchbox", { name: "Search documents" });

async function draftSearch(value: string): Promise<void> {
  await fireEvent.input(searchBox(), { target: { value } });
}

async function draftDescendingSort(field: string): Promise<void> {
  await fireEvent.click(screen.getByRole("button", { name: "Filter" }));
  await fireEvent.click(screen.getByRole("combobox", { name: /^Sort by:/ }));
  await fireEvent.click(screen.getByRole("option", { name: field }));
  await fireEvent.click(screen.getByRole("combobox", { name: "Direction: Ascending" }));
  await fireEvent.click(screen.getByRole("option", { name: "Descending" }));
}

async function submitSearch(value: string): Promise<void> {
  const input = await screen.findByRole("searchbox", {
    name: "Search documents",
  });
  await fireEvent.input(input, { target: { value } });
  await fireEvent.submit(input.closest("form")!);
}

it("opens verified text context for a selected result from a plain top-bar search", async () => {
  const file = {
    ...node(2, "message.eml", baseVersion),
    mime_type: "message/rfc822; charset=utf-8",
  };
  const harness = installHarness({
    profiles: [rerankingProfile],
    files: [file],
    baseReport: report("hybrid", [result(file, 1, "needle excerpt")]),
  });
  vi.mocked(rendition.resolveRenditionText).mockResolvedValue(readyText);
  vi.mocked(rendition.readVerifiedRenditionText).mockResolvedValue(
    "Needle appears first. The tax return follows.",
  );

  render(App);
  await screen.findByRole("checkbox", { name: "Rerank results" });
  await submitSearch("needle");
  await screen.findByText("needle excerpt");
  await draftSearch("draft only");
  await fireEvent.click((await screen.findByText("needle excerpt")).closest("tr")!);

  const text = await screen.findByLabelText("Verified text of message.eml");
  const queryMarks = () =>
    [...text.querySelectorAll('mark[data-source="query"]')].map((mark) => mark.textContent);
  await waitFor(() => expect(queryMarks()).toEqual(["Needle"]));
  expect(harness.searchHighlightQueries).toEqual(["needle"]);
  expect(harness.highlightQueries).toEqual([]);
  expect(rendition.resolveRenditionText).toHaveBeenCalledWith(
    "short-lived",
    expect.objectContaining({ nodeID: file.id, name: file.name }),
    expect.any(Number),
    "private",
    undefined,
    expect.any(AbortSignal),
    true,
  );

  // A quoted phrase reaches the marks as one term, not split on whitespace.
  await submitSearch('"tax return"');
  await waitFor(() => expect(queryMarks()).toEqual(["tax return"]));
  expect(harness.searchHighlightQueries).toEqual(["needle", '"tax return"']);
});

it("reads a saved web page's decoded text from a meaning search", async () => {
  const file = { ...node(2, "page.mht", baseVersion), mime_type: "multipart/related" };
  const harness = installHarness({
    profiles: [rerankingProfile],
    files: [file],
    baseReport: report("hybrid", [result(file, 1, "needle excerpt")]),
  });
  const actual = await vi.importActual<typeof rendition>("./renditionText.js");
  vi.mocked(rendition.resolveRenditionText).mockImplementation(actual.resolveRenditionText);
  vi.mocked(rendition.readVerifiedRenditionText).mockResolvedValue("A decoded needle.");
  const requests: Record<string, unknown>[] = [];
  const serve = harness.fetchMock.getMockImplementation()!;
  harness.fetchMock.mockImplementation(async (input, init) => {
    if (String(input) !== "/api/v1/renditions/text") return serve(input, init);
    const body = JSON.parse(String(init?.body));
    requests.push(body);
    const { node_id, revision, version_id, blob_hash, size } = body;
    return Response.json({
      state: "ready",
      source: { node_id, revision, version_id, blob_hash, size, media_type: file.mime_type },
      profile: {
        name: "docbank-web-page-text",
        configuration: "configured",
        fingerprint: "9".repeat(64),
      },
      generation_id: "",
      attachment_id: "d".repeat(64),
      build_id: "e".repeat(64),
      artifact: {
        id: "synthetic-text",
        sha256: "f".repeat(64),
        size: 100,
        media_type: "text/markdown; charset=utf-8",
      },
    });
  });

  render(App);
  await screen.findByRole("checkbox", { name: "Rerank results" });
  await submitSearch("needle");
  await fireEvent.click((await screen.findByText("needle excerpt")).closest("tr")!);
  await fireEvent.click(await screen.findByRole("tab", { name: "Text" }));

  const text = await screen.findByLabelText("Verified text of page.mht");
  await waitFor(() => expect(text.textContent).toBe("A decoded needle."));
  expect(requests.at(-1)).toMatchObject({ profile: "private", allow_web_page_fallback: true });
});

it.each([
  ["returns the selected result from Text to Preview after a different query", "needle evidence"],
  ["keeps the selected result on Text when the same query runs again", "needle"],
])("%s", async (_name, next) => {
  const file = node(2, "report.txt", baseVersion);
  const options: HarnessOptions = {
    profiles: [rerankingProfile],
    files: [file],
    baseReport: report("hybrid", [result(file, 1, "needle excerpt")]),
  };
  installHarness(options);
  vi.mocked(rendition.resolveRenditionText).mockResolvedValue(readyText);
  vi.mocked(rendition.readVerifiedRenditionText).mockResolvedValue(
    "A synthetic needle with evidence.",
  );
  const previewSelected = () =>
    screen.getByRole("tab", { name: "Preview" }).getAttribute("aria-selected");

  render(App);
  await screen.findByRole("checkbox", { name: "Rerank results" });
  await submitSearch("needle");
  await fireEvent.click((await screen.findByText("needle excerpt")).closest("tr")!);
  await screen.findByText("1 match");
  await fireEvent.click(screen.getByRole("tab", { name: "Text" }));
  expect(previewSelected()).toBe("false");

  // A refresh of the accepted search keeps the reader's tab.
  options.rerankReport = rerankedReport(file, "reranked needle excerpt");
  await fireEvent.click(screen.getByRole("checkbox", { name: "Rerank results" }));
  await screen.findByText("reranked needle excerpt");
  expect(previewSelected()).toBe("false");

  // New rows prove the search was accepted before the tab is checked.
  options.rerankReport = rerankedReport(file, "resubmitted needle excerpt");
  await submitSearch(next);
  await screen.findByText("resubmitted needle excerpt");
  if (next === "needle") {
    expect(previewSelected()).toBe("false");
    return;
  }
  expect(previewSelected()).toBe("true");
  expect(await screen.findByText("Match 1 of 2")).toBeTruthy();
});

it.each([
  [true, false],
  [true, true],
  [false, false],
  [false, true],
])(
  "keeps folder name matches with embeddings=%s and live files=%s",
  async (embeddings, liveFiles) => {
    const folder: Node = {
      id: 3,
      parent_id: 1,
      name: "invoices",
      kind: "dir",
      size: 0,
      revision: 1,
      created_at: "2026-09-21T00:00:00Z",
      modified_at: "2026-09-21T00:00:00Z",
      path: "/invoices",
    };
    const file = node(2, "invoices.txt", baseVersion);
    const harness = installHarness({
      profiles: [
        {
          ...rerankingProfile,
          embedding_bindings: embeddings ? ["embed"] : [],
        },
      ],
      files: liveFiles ? [folder, file] : [folder],
      baseReport: report(
        embeddings ? "hybrid" : "lexical",
        liveFiles ? [result(file, 1, "invoice excerpt")] : [],
      ),
      rerankReport: rerankedReport(file, "invoice excerpt"),
      tagSearch: {
        hits: [
          { node: folder, path: folder.path, match: "name" },
          ...(liveFiles ? [{ node: file, path: file.path, match: "name" }] : []),
        ],
        limit: 1000,
        truncated: false,
      },
    });
    render(App);
    await screen.findByRole("button", { name: "Open" });
    await submitSearch("invoices");
    expect(await screen.findByRole("cell", { name: "/invoices" })).toBeTruthy();
    if (embeddings && liveFiles) {
      await screen.findByText("invoice excerpt");
      await fireEvent.click(screen.getByRole("checkbox", { name: "Rerank results" }));
      await screen.findByText("Reranked results applied.");
      expect(screen.getByRole("cell", { name: "/invoices" })).toBeTruthy();
      expect(
        screen.getAllByRole("row").filter((row) => row.textContent?.includes("invoices.txt")),
      ).toHaveLength(1);
      expect(harness.postBodies.at(-1)).toMatchObject({
        mode: "hybrid",
        rerank: true,
      });
    } else {
      expect(screen.queryByText("No documents match the current filter.")).toBeNull();
      expect(harness.postBodies).toHaveLength(embeddings ? 1 : 0);
      if (!embeddings) expect(harness.legacyCalls()).toBe(1);
    }
  },
);

it("keeps names and text on GET without a processing profile", async () => {
  const file = node(2, "existing.txt", baseVersion);
  const { fetchMock } = installHarness({
    profiles: [],
    files: [file],
    baseReport: report("lexical", [result(file, 1, "unused")]),
    tagSearch: {
      hits: [{ node: file, path: file.path, match: "content" }],
      limit: 1000,
      truncated: false,
      tag_id: tagID,
    },
  });
  render(App);
  await screen.findAllByText("existing.txt");
  await screen.findByRole("button", { name: "Move to trash" });
  await fireEvent.click(
    await screen.findByRole("combobox", {
      name: "Browse or filter by tag: All tags",
    }),
  );
  await fireEvent.click(screen.getByRole("option", { name: "reviewed (1)" }));
  await submitSearch("existing");
  await screen.findByText("/existing.txt");
  expect(
    fetchMock.mock.calls.some(
      ([input, init]) =>
        String(input).startsWith("/api/v1/search?") && (init?.method ?? "GET") === "GET",
    ),
  ).toBe(true);
  const searchURL = fetchMock.mock.calls
    .map(([input]) => String(input))
    .find((input) => input.startsWith("/api/v1/search?"));
  expect(searchURL).toContain("limit=1000");
  expect(searchURL).toContain(`tag_id=${tagID}`);
  expect(
    fetchMock.mock.calls.some(
      ([input, init]) => String(input) === "/api/v1/search" && init?.method === "POST",
    ),
  ).toBe(false);
  expect(screen.queryByText("Reranking results… Base results are shown.")).toBeNull();
});

it("shows base rows while reranking and applies the validated order", async () => {
  const baseFile = node(2, "base.txt", baseVersion);
  const rerankedFile = node(3, "reranked.txt", rerankedVersion);
  const harness = installHarness({
    profiles: [rerankingProfile],
    files: [baseFile, rerankedFile],
    baseReport: report("hybrid", [result(baseFile, 1, "base excerpt")]),
    rerankReport: rerankedReport(rerankedFile, "reranked excerpt"),
    rerankPending: true,
  });
  render(App);
  await screen.findAllByText("base.txt");
  await screen.findByRole("button", { name: "Move to trash" });
  await fireEvent.click(screen.getByRole("checkbox", { name: "Rerank results" }));
  await submitSearch("annual report");
  expect(await screen.findByText("base excerpt")).toBeTruthy();
  expect(await screen.findByText("Reranking results… Base results are shown.")).toBeTruthy();
  expect(screen.queryByText("reranked excerpt")).toBeNull();
  harness.resolveRerank(
    Response.json(
      report("hybrid", [result(rerankedFile, 1, "reranked excerpt")], {
        outcome: "applied",
        candidate_count: 1,
      }),
    ),
  );
  await screen.findByText("reranked excerpt");
  expect(screen.queryByText("base excerpt")).toBeNull();
  expect(harness.postBodies).toHaveLength(2);
  expect(harness.postBodies[0]?.rerank).toBeUndefined();
  expect(harness.postBodies[1]?.rerank).toBe(true);
});

it("returns to the results when reranking is toggled on a tool page", async () => {
  const file = node(2, "base.txt", baseVersion);
  const harness = installHarness({
    profiles: [rerankingProfile],
    files: [file],
    baseReport: report("hybrid", [result(file, 1, "base excerpt")]),
    rerankReport: rerankedReport(file, "reranked excerpt"),
  });
  const search = harness.fetchMock.getMockImplementation()!;
  harness.fetchMock.mockImplementation(async (input, init) =>
    String(input).startsWith("/api/v1/trash?")
      ? Response.json({ items: [], total: 0, limit: 1000, offset: 0 })
      : search(input, init),
  );
  render(App);
  await screen.findAllByText("base.txt");
  await submitSearch("annual report");
  expect(await screen.findByText("base excerpt")).toBeTruthy();
  await fireEvent.click(screen.getByRole("button", { name: "Recoverable trash" }));
  await screen.findByRole("main", { name: "Trash" });

  await fireEvent.click(screen.getByRole("checkbox", { name: "Rerank results" }));
  expect(await screen.findByText("reranked excerpt")).toBeTruthy();
  expect(location.pathname).toBe("/");
  expect(screen.queryByRole("main", { name: "Trash" })).toBeNull();
});

it("refreshes live nodes before replacing rows with reranked results", async () => {
  const file = node(2, "base.txt", baseVersion);
  const renamed = { ...file, name: "renamed.txt", path: "/renamed.txt" };
  const harness = installHarness({
    profiles: [rerankingProfile],
    files: [file],
    rerankNode: renamed,
    baseReport: report("hybrid", [result(file, 1, "base excerpt")]),
    rerankReport: rerankedReport(file, "reranked excerpt"),
  });
  render(App);
  await screen.findAllByText("base.txt");
  await fireEvent.click(await screen.findByRole("checkbox", { name: "Rerank results" }));
  await submitSearch("annual report");
  await screen.findByText("reranked excerpt");
  expect(screen.getAllByText("/renamed.txt").length).toBeGreaterThan(0);
  expect(harness.postBodies[1]?.rerank).toBe(true);
});

it("ignores a rerank response after switching to Names and text", async () => {
  const baseFile = node(2, "base.txt", baseVersion);
  const rerankedFile = node(3, "reranked.txt", rerankedVersion);
  const harness = installHarness({
    profiles: [rerankingProfile],
    files: [baseFile, rerankedFile],
    baseReport: report("hybrid", [result(baseFile, 1, "base excerpt")]),
    rerankPending: true,
    tagSearch: nameHits(baseFile),
  });
  render(App);
  await screen.findAllByText("base.txt");
  await screen.findByRole("button", { name: "Move to trash" });
  await fireEvent.click(screen.getByRole("checkbox", { name: "Rerank results" }));
  await submitSearch("annual report");
  await screen.findByText("Reranking results… Base results are shown.");
  await fireEvent.click(screen.getByRole("checkbox", { name: "Rerank results" }));
  harness.resolveRerank(
    Response.json(
      report("hybrid", [result(rerankedFile, 1, "reranked excerpt")], {
        outcome: "applied",
        candidate_count: 1,
      }),
    ),
  );
  await waitFor(() =>
    expect(screen.queryByText("Reranking results… Base results are shown.")).toBeNull(),
  );
  await waitFor(() => expect(screen.queryByText("reranked excerpt")).toBeNull());
  expect(screen.getByText("/base.txt")).toBeTruthy();
});

it.each([false, true])(
  "reports a search whose rerank is superseded after base results, abort rejects=%s",
  async (rerankAbortable) => {
    const action = vi.spyOn(actions, "reportSearch").mockImplementation(() => {});
    const file = node(2, "base.txt", baseVersion);
    const harness = installHarness({
      profiles: [rerankingProfile],
      files: [file],
      baseReport: report("hybrid", [result(file, 1, "base excerpt")]),
      rerankPending: true,
      rerankAbortable,
      tagSearch: nameHits(file),
    });
    render(App);
    await screen.findAllByText("base.txt");
    await fireEvent.click(await screen.findByRole("checkbox", { name: "Rerank results" }));
    await submitSearch("annual report");
    await screen.findByText("Reranking results… Base results are shown.");
    await fireEvent.click(screen.getByRole("checkbox", { name: "Rerank results" }));
    if (!rerankAbortable)
      harness.resolveRerank(Response.json(rerankedReport(file, "reranked excerpt")));
    await waitFor(() => expect(action.mock.calls).toEqual([["short-lived", "hybrid", false]]));
  },
);

it("reports completed searches and a failed submission once, not reruns", async () => {
  const searchAction = vi.spyOn(actions, "reportSearch").mockImplementation(() => {});
  const failure = vi.spyOn(actions, "reportFailure").mockImplementation(() => {});
  const file = node(2, "base.txt", baseVersion);
  const options: HarnessOptions = {
    profiles: [rerankingProfile],
    files: [file],
    baseReport: report("hybrid", [result(file, 1, "base excerpt")]),
    rerankPending: true,
  };
  const harness = installHarness(options);
  render(App);
  await screen.findAllByText("base.txt");
  const toggle = await screen.findByRole("checkbox", {
    name: "Rerank results",
  });
  await fireEvent.click(toggle);
  await submitSearch("annual report");
  await screen.findByText("Reranking results… Base results are shown.");
  expect(screen.getByText("base excerpt")).toBeTruthy();
  expect(searchAction.mock.calls).toEqual([]);
  harness.resolveRerank(Response.json(rerankedReport(file, "reranked excerpt")));
  await waitFor(() =>
    expect(screen.queryByText("Reranking results… Base results are shown.")).toBeNull(),
  );
  await screen.findByText("reranked excerpt");
  await waitFor(() => expect(searchAction.mock.calls).toEqual([["short-lived", "hybrid", false]]));
  await fireEvent.click(toggle);
  await waitFor(() => expect(harness.postBodies.filter((body) => !body.rerank)).toHaveLength(2));
  await screen.findByText("base excerpt");
  // Refresh and settings changes rerun the accepted search without a new action.
  await fireEvent.click(screen.getByRole("button", { name: "Refresh current view" }));
  await waitFor(() => expect(harness.postBodies.filter((body) => !body.rerank)).toHaveLength(3));
  await screen.findByText("base excerpt");
  expect(searchAction.mock.calls).toHaveLength(1);
  await submitSearch("new query");
  await waitFor(() => expect(searchAction.mock.calls).toHaveLength(2));
  options.baseSearchStatus = 500;
  options.legacySearchStatus = 500;
  searchAction.mockClear();
  await submitSearch("failed query");
  await waitFor(() => expect(screen.getByRole("alert").textContent).toContain("HTTP 500"));
  expect(searchAction).not.toHaveBeenCalled();
  expect(failure).toHaveBeenCalledExactlyOnceWith("short-lived", "search", expect.any(Error));
  // A refresh that fails again reports nothing.
  const calls = harness.legacyCalls();
  await fireEvent.click(screen.getByRole("button", { name: "Refresh current view" }));
  await waitFor(() => expect(harness.legacyCalls()).toBe(calls + 1));
  expect(failure).toHaveBeenCalledOnce();
});

it("keeps the current selection when reranking replaces the rows", async () => {
  const baseFile = node(2, "base.txt", baseVersion);
  const rerankedFile = node(3, "reranked.txt", rerankedVersion);
  const harness = installHarness({
    profiles: [rerankingProfile],
    files: [baseFile, rerankedFile],
    baseReport: report("hybrid", [
      result(baseFile, 1, "base excerpt"),
      result(rerankedFile, 2, "second excerpt"),
    ]),
    rerankReport: report(
      "hybrid",
      [result(rerankedFile, 1, "reranked excerpt"), result(baseFile, 2, "base excerpt")],
      { outcome: "applied", candidate_count: 2 },
    ),
    rerankPending: true,
  });
  render(App);
  await screen.findAllByText("base.txt");
  await screen.findByRole("button", { name: "Move to trash" });
  await fireEvent.click(screen.getByRole("checkbox", { name: "Rerank results" }));
  await submitSearch("annual report");
  await screen.findByText("second excerpt");
  await fireEvent.keyDown(window, { key: "j" });
  await fireEvent.keyDown(window, { key: "/" });
  expect(document.activeElement).toBe(searchBox());
  expect(document.querySelector('tr[data-node-id="3"]')?.getAttribute("aria-selected")).toBe(
    "true",
  );
  harness.resolveRerank(
    Response.json(
      report(
        "hybrid",
        [result(rerankedFile, 1, "reranked excerpt"), result(baseFile, 2, "base excerpt")],
        { outcome: "applied", candidate_count: 2 },
      ),
    ),
  );
  await screen.findByText("reranked excerpt");
  expect(
    harness.fetchMock.mock.calls.filter(
      ([input, init]) => init?.signal && /^\/api\/v1\/nodes\/\d+$/.test(String(input)),
    ),
  ).toHaveLength(4);
  expect(document.querySelector('tr[data-node-id="3"]')?.getAttribute("aria-selected")).toBe(
    "true",
  );
});

it("keeps base rows with a named degradation note", async () => {
  const file = node(2, "timeout.txt", baseVersion);
  const harness = installHarness({
    profiles: [rerankingProfile],
    files: [file],
    baseReport: report("hybrid", [result(file, 1, "kept excerpt")]),
    rerankReport: report(
      "hybrid",
      [result(file, 1, "kept excerpt")],
      { outcome: "degraded", cause: "timed_out", candidate_count: 1 },
      ["reranking_degraded"],
    ),
  });
  render(App);
  await screen.findAllByText("timeout.txt");
  await screen.findByRole("button", { name: "Move to trash" });
  await fireEvent.click(screen.getByRole("checkbox", { name: "Rerank results" }));
  await submitSearch("slow provider");
  await screen.findByText("kept excerpt");
  await screen.findByText(/Reranking unavailable \(timed_out\)/);
  expect(harness.postBodies).toHaveLength(2);
});

it("reruns the accepted query when profiles arrive after legacy results", async () => {
  const file = node(2, "legacy.txt", baseVersion);
  const harness = installHarness({
    profiles: [],
    profilesPending: true,
    files: [file],
    baseReport: report("hybrid", [result(file, 1, "natural excerpt")]),
    tagSearch: nameHits(file),
  });
  render(App);
  await submitSearch("annual report");
  await screen.findAllByText("/legacy.txt");

  harness.resolveProfiles(Response.json([embeddingProfile]));
  await screen.findByText("natural excerpt");
  expect(screen.getByRole("combobox", { name: "Search syntax: Plain words" })).toBeTruthy();
  expect(harness.postBodies[0]?.mode).toBe("hybrid");
});

it.each([
  ["after", false],
  ["before", true],
])(
  "shows the off hint when profile discovery finds none %s names-and-text results land",
  async (_, legacyPending) => {
    const file = node(2, "late.txt", baseVersion);
    const harness = installHarness({
      profiles: [],
      profilesPending: true,
      legacyPending,
      localText: { status: () => localOff },
      files: [file],
      baseReport: report("lexical", []),
      tagSearch: {
        hits: [{ node: file, path: file.path, match: "content" }],
        limit: 1000,
      },
    });
    render(App);
    await submitSearch("late");
    if (!legacyPending) {
      await screen.findByText("/late.txt");
      expect(screen.queryByText(/Search by meaning is off/)).toBeNull();
    }
    harness.resolveProfiles(Response.json([]));
    if (legacyPending)
      harness.resolveLegacy(
        Response.json({
          hits: [{ node: file, path: file.path, match: "content" }],
          limit: 1000,
        }),
      );
    const hint = await meaningHint();
    expect(screen.getByText("/late.txt")).toBeTruthy();
    expect(await within(hint).findByRole("button", { name: "Turn on" })).toBeTruthy();
  },
);

it("restarts search settings with the accepted query instead of the draft", async () => {
  const file = node(2, "accepted.txt", baseVersion);
  const harness = installHarness({
    profiles: [rerankingProfile],
    files: [file],
    baseReport: report("hybrid", [result(file, 1, "accepted excerpt")]),
  });
  render(App);
  await screen.findByRole("combobox", { name: "Search syntax: Plain words" });
  await submitSearch("accepted query");
  await screen.findByText("accepted excerpt");

  await draftSearch("draft query");
  await fireEvent.click(screen.getByRole("checkbox", { name: "Rerank results" }));
  await waitFor(() => expect(harness.postBodies.length).toBeGreaterThanOrEqual(2));
  expect(harness.postBodies[1]?.query).toBe("accepted query");
});

it("defers the profile default until a pending legacy search is accepted", async () => {
  const file = node(2, "pending.txt", baseVersion);
  const harness = installHarness({
    profiles: [],
    profilesPending: true,
    files: [file],
    baseReport: report("hybrid", [result(file, 1, "natural excerpt")]),
    legacyPending: true,
    tagSearch: nameHits(file),
  });
  render(App);
  await submitSearch("annual report");
  await waitFor(() =>
    expect(
      harness.fetchMock.mock.calls.some(([input]) => String(input).startsWith("/api/v1/search?")),
    ).toBe(true),
  );
  harness.resolveProfiles(Response.json([embeddingProfile]));
  harness.resolveLegacy(Response.json(nameHits(file)));
  await screen.findByText("natural excerpt");
  expect(screen.getByRole("combobox", { name: "Search syntax: Plain words" })).toBeTruthy();
  expect(harness.postBodies[0]?.mode).toBe("hybrid");
});

it("does not rerun the accepted query after a pending legacy search fails", async () => {
  const file = node(2, "first.txt", baseVersion);
  const harness = installHarness({
    profiles: [],
    profilesPending: true,
    files: [file],
    baseReport: report("hybrid", []),
    legacyFailureAfter: 1,
    legacyFailurePending: true,
    tagSearch: nameHits(file),
  });
  render(App);
  await submitSearch("first query");
  await screen.findAllByText("/first.txt");
  await submitSearch("second query");
  await waitFor(() => expect(harness.legacyCalls()).toBe(2));

  harness.resolveProfiles(Response.json([embeddingProfile]));
  harness.resolveLegacyFailure(new Response("legacy search failure", { status: 500 }));
  await waitFor(() => expect(screen.getByRole("alert").textContent).toContain("HTTP 500"));
  await settle();
  expect(harness.legacyCalls()).toBe(2);
  expect(screen.getByRole("combobox", { name: "Search syntax: Plain words" })).toBeTruthy();
});

it("does not rerun an old query while folder navigation is pending", async () => {
  const folder = {
    ...node(3, "folder", baseVersion),
    kind: "dir",
    mime_type: "",
    path: "/folder",
  };
  const file = node(2, "old-result.txt", baseVersion);
  const harness = installHarness({
    profiles: [],
    profilesPending: true,
    files: [folder, file],
    childrenPending: true,
    baseReport: report("hybrid", [result(file, 1, "old natural result")]),
    tagSearch: nameHits(folder),
  });
  render(App);
  await screen.findAllByText("folder");
  await submitSearch("old query");
  await screen.findAllByText("/folder");
  await waitFor(() => expect(document.querySelector('tr[data-node-id="3"]')).not.toBeNull());
  await fireEvent.dblClick(document.querySelector('tr[data-node-id="3"]')!);
  await settle(() => harness.resolveProfiles(Response.json([embeddingProfile])));
  expect(harness.postBodies).toHaveLength(0);
  harness.resolveChildren(
    Response.json({
      directory: folder,
      items: [],
      total: 0,
      limit: 1000,
      offset: 0,
    }),
  );
  await screen.findByText("/folder");
  expect(screen.getByRole("combobox", { name: "Search syntax: Plain words" })).toBeTruthy();
});

it("reports a Names and text GET failure without retrying it as a fallback", async () => {
  const { fetchMock } = installHarness({
    profiles: [],
    files: [node(2, "legacy.txt", baseVersion)],
    baseReport: report("lexical", []),
    legacySearchStatus: 500,
  });
  render(App);
  await screen.findAllByText("legacy.txt");
  await submitSearch("legacy");
  await waitFor(() => expect(screen.getByRole("alert").textContent).toContain("HTTP 500"));
  expect(
    fetchMock.mock.calls.filter(([input]) => String(input).startsWith("/api/v1/search?")).length,
  ).toBe(1);
});

it("sends the selected tag filter in the all-live scope", async () => {
  const file = node(2, "tagged.txt", baseVersion);
  const harness = installHarness({
    profiles: [embeddingProfile],
    files: [file],
    baseReport: report("hybrid", [result(file, 1, "tagged excerpt")]),
  });
  render(App);
  await screen.findAllByText("tagged.txt");
  await fireEvent.click(
    await screen.findByRole("combobox", {
      name: "Browse or filter by tag: All tags",
    }),
  );
  await fireEvent.click(screen.getByRole("option", { name: "reviewed (1)" }));
  await submitSearch("tagged");
  await screen.findByText("tagged excerpt");
  expect(harness.postBodies[0]?.scope).toEqual({
    kind: "all_live",
    filters: { tag_id: tagID },
  });
  expect(harness.postBodies[0]).not.toHaveProperty("fence");
});

it("shows the empty-population note and reports a submitted search once", async () => {
  const searchRun = vi.spyOn(actions, "reportSearch").mockImplementation(() => {});
  const failure = vi.spyOn(actions, "reportFailure").mockImplementation(() => {});
  const file = node(2, "empty.txt", baseVersion);
  const harness = installHarness({
    profiles: [rerankingProfile],
    files: [file],
    rerankReport: report("hybrid", [], {
      outcome: "skipped",
      candidate_count: 0,
    }),
    baseReport: {
      ...report("hybrid", []),
      coverage: {
        binding_required: true,
        scoped_documents: 0,
        complete_documents: 0,
        state: "complete",
      },
    },
  });
  render(App);
  await screen.findAllByText("empty.txt");
  await fireEvent.click(screen.getByRole("checkbox", { name: "Rerank results" }));
  await submitSearch("nothing");
  await screen.findByText("No documents match the current filter.");
  expect(harness.postBodies).toHaveLength(1);
  expect(searchRun).toHaveBeenCalledExactlyOnceWith("short-lived", "hybrid", true);
  await fireEvent.click(screen.getByRole("button", { name: "Refresh current view" }));
  await waitFor(() => expect(harness.postBodies).toHaveLength(2));
  expect(searchRun).toHaveBeenCalledOnce();
  expect(failure).not.toHaveBeenCalled();
});

it("keeps a non-401 processing failure on the legacy GET path", async () => {
  const failure = vi.spyOn(actions, "reportFailure").mockImplementation(() => {});
  const file = node(2, "fallback.txt", baseVersion);
  const harness = installHarness({
    profiles: [rerankingProfile],
    files: [file],
    baseReport: report("hybrid", []),
    baseSearchStatus: 500,
    legacySearchStatus: undefined,
    tagSearch: nameHits(file),
  });
  render(App);
  await screen.findAllByText("fallback.txt");
  await fireEvent.click(screen.getByRole("checkbox", { name: "Rerank results" }));
  await submitSearch("fallback");
  await screen.findByText("/fallback.txt");
  await screen.findByText(/Natural-language search unavailable/);
  expect(screen.getByRole("combobox", { name: "Search syntax: Plain words" })).toBeTruthy();
  expect(screen.queryByRole("checkbox", { name: "Rerank results" })).toBeNull();
  expect(harness.postBodies).toHaveLength(1);
  expect(
    harness.fetchMock.mock.calls.filter(([input]) => String(input).startsWith("/api/v1/search?"))
      .length,
  ).toBe(1);
  expect(failure).not.toHaveBeenCalled();
});

it("retries a failed meaning search by meaning and reranks it again", async () => {
  const file = node(2, "report.txt", baseVersion);
  const options: HarnessOptions = {
    profiles: [rerankingProfile],
    files: [],
    baseReport: report("hybrid", [result(file, 1, "tax excerpt")]),
    baseSearchStatus: 500,
    legacySearchStatus: 500,
  };
  const harness = installHarness(options);
  render(App);
  await fireEvent.click(await screen.findByRole("checkbox", { name: "Rerank results" }));
  await submitSearch("tax form");
  await screen.findByText("Can't load documents");
  expect(screen.queryByRole("checkbox", { name: "Rerank results" })).toBeNull();
  await draftSearch("unsent");

  options.files = [file];
  delete options.baseSearchStatus;
  delete options.legacySearchStatus;
  harness.postBodies.length = 0;
  await fireEvent.click(screen.getByRole("button", { name: "Try again" }));

  await waitFor(() => expect(harness.postBodies).toHaveLength(2));
  expect(harness.postBodies.map((body) => [body.query, body.rerank])).toEqual([
    ["tax form", undefined],
    ["tax form", true],
  ]);
  const checkbox = await screen.findByRole("checkbox", {
    name: "Rerank results",
  });
  expect((checkbox as HTMLInputElement).checked).toBe(true);
});

it("reports a failed lookup of the only hit as a failed load, not an empty search", async () => {
  const searchAction = vi.spyOn(actions, "reportSearch").mockImplementation(() => {});
  const failure = vi.spyOn(actions, "reportFailure").mockImplementation(() => {});
  const file = node(2, "report.txt", baseVersion);
  const options: HarnessOptions = {
    profiles: [rerankingProfile],
    files: [],
    baseReport: report("hybrid", [result(file, 1, "tax excerpt")]),
    nodeFailure: { id: file.id, status: 503 },
  };
  const harness = installHarness(options);
  render(App);
  await screen.findByRole("checkbox", { name: "Rerank results" });
  await submitSearch("tax form");

  await screen.findByText("Can't load documents");
  expect(screen.getByText("Error code: 503")).toBeTruthy();
  expect(screen.queryByText("No matching documents")).toBeNull();
  expect(failure).toHaveBeenCalledExactlyOnceWith("short-lived", "search", expect.any(Error));
  expect(searchAction).not.toHaveBeenCalled();
  expect(harness.misses).toEqual([]);

  options.files = [file];
  delete options.nodeFailure;
  await fireEvent.click(screen.getByRole("button", { name: "Try again" }));
  await screen.findByText("tax excerpt");

  options.nodeFailure = { id: file.id, status: 503 };
  await fireEvent.click(screen.getByRole("button", { name: "Refresh current view" }));
  await screen.findByRole("alert");
  expect(screen.getByText("tax excerpt")).toBeTruthy();
});

it("removes the incomplete-results message once reranking loads every document", async () => {
  const kept = node(2, "kept.txt", baseVersion);
  const lost = node(3, "lost.txt", rerankedVersion);
  const options: HarnessOptions = {
    profiles: [rerankingProfile],
    files: [kept, lost],
    baseReport: report("hybrid", [
      result(kept, 1, "kept excerpt"),
      result(lost, 2, "lost excerpt"),
    ]),
    rerankReport: report("hybrid", [result(lost, 1, "reranked excerpt")], {
      outcome: "applied",
      candidate_count: 2,
    }),
    rerankPending: true,
    nodeFailure: { id: lost.id, status: 503 },
  };
  const harness = installHarness(options);
  render(App);
  await screen.findAllByText("lost.txt");
  await fireEvent.click(await screen.findByRole("checkbox", { name: "Rerank results" }));
  await submitSearch("tax form");
  await screen.findByText("kept excerpt");
  expect(screen.getByRole("alert").textContent).toContain("couldn't be loaded");

  delete options.nodeFailure;
  harness.resolveRerank(Response.json(options.rerankReport));

  await screen.findByText("reranked excerpt");
  expect(screen.queryByRole("alert")).toBeNull();
});

it("reranks and keeps the message when a document missing from the base results still fails", async () => {
  const kept = node(2, "kept.txt", baseVersion);
  const lost = node(3, "lost.txt", rerankedVersion);
  installHarness({
    profiles: [rerankingProfile],
    files: [kept, lost],
    baseReport: report("hybrid", [
      result(kept, 1, "kept excerpt"),
      result(lost, 2, "lost excerpt"),
    ]),
    rerankReport: report(
      "hybrid",
      [result(lost, 1, "lost excerpt"), result(kept, 2, "reranked excerpt")],
      { outcome: "applied", candidate_count: 2 },
    ),
    nodeFailure: { id: lost.id, status: 503 },
  });
  render(App);
  await screen.findAllByText("lost.txt");
  await fireEvent.click(await screen.findByRole("checkbox", { name: "Rerank results" }));
  await submitSearch("tax form");

  await screen.findByText("reranked excerpt");
  expect(screen.getByRole("alert").textContent).toContain("couldn't be loaded");
});

it("reranks without a message when the only failed lookup is listed by name", async () => {
  const named = node(2, "named.txt", baseVersion);
  const other = node(3, "other.txt", rerankedVersion);
  installHarness({
    profiles: [rerankingProfile],
    files: [named, other],
    baseReport: report("hybrid", [result(named, 1, "named"), result(other, 2, "base excerpt")]),
    rerankReport: report(
      "hybrid",
      [result(other, 1, "reranked excerpt"), result(named, 2, "named")],
      { outcome: "applied", candidate_count: 2 },
    ),
    tagSearch: nameHits(named),
    nodeFailure: { id: named.id, status: 503 },
  });
  render(App);
  await screen.findAllByText("named.txt");
  await fireEvent.click(await screen.findByRole("checkbox", { name: "Rerank results" }));
  await submitSearch("named");

  await screen.findByText("reranked excerpt");
  expect(document.querySelector('tr[data-node-id="2"]')).toBeTruthy();
  expect(screen.queryByRole("alert")).toBeNull();
});

it("keeps the base results when a reranked document can't be looked up", async () => {
  const file = node(2, "report.txt", baseVersion);
  const options: HarnessOptions = {
    profiles: [rerankingProfile],
    files: [file],
    baseReport: report("hybrid", [result(file, 1, "base excerpt")]),
    rerankReport: rerankedReport(file, "reranked excerpt"),
    rerankPending: true,
  };
  const harness = installHarness(options);
  render(App);
  await screen.findAllByText("report.txt");
  await fireEvent.click(await screen.findByRole("checkbox", { name: "Rerank results" }));
  await submitSearch("tax form");
  await screen.findByText("base excerpt");

  options.nodeFailure = { id: file.id, status: 503 };
  harness.resolveRerank(Response.json(options.rerankReport));

  await screen.findByText(/^Reranking failed: .*Base results remain\.$/);
  expect(screen.getByText("base excerpt")).toBeTruthy();
});

it("keeps the base results when reranking leaves no rows after a failed lookup", async () => {
  const gone = node(2, "gone.txt", baseVersion);
  const lost = node(3, "lost.txt", rerankedVersion);
  const options: HarnessOptions = {
    profiles: [rerankingProfile],
    files: [gone],
    baseReport: report("hybrid", [result(gone, 1, "base excerpt")]),
    rerankReport: report(
      "hybrid",
      [result(gone, 1, "base excerpt"), result(lost, 2, "lost excerpt")],
      { outcome: "applied", candidate_count: 2 },
    ),
    rerankPending: true,
  };
  const harness = installHarness(options);
  render(App);
  await screen.findAllByText("gone.txt");
  await fireEvent.click(await screen.findByRole("checkbox", { name: "Rerank results" }));
  await submitSearch("tax form");
  await screen.findByText("base excerpt");

  options.files = [];
  options.nodeFailure = { id: lost.id, status: 503 };
  harness.resolveRerank(Response.json(options.rerankReport));

  await screen.findByText(/^Reranking failed: .*Base results remain\.$/);
  expect(screen.getByText("base excerpt")).toBeTruthy();
});

function searchWithMeaningOff(localText: HarnessOptions["localText"]) {
  const file = node(2, "notes.txt", baseVersion);
  return installHarness({
    profiles: [],
    files: [file],
    baseReport: report("lexical", []),
    tagSearch: {
      hits: [{ node: file, path: file.path, match: "content" }],
      limit: 1000,
    },
    localText,
  });
}

async function meaningHint(): Promise<HTMLElement> {
  return waitFor(() => {
    const line = [...document.querySelectorAll<HTMLElement>(".search-note")].find((note) =>
      /search by meaning|Restart required/i.test(note.textContent ?? ""),
    );
    if (!line) throw new Error("the search by meaning hint is not shown");
    return line;
  });
}

async function openSearchByMeaning(): Promise<HTMLElement> {
  await meaningHint();
  return openSearchByMeaningSettings();
}

async function closeSettings(): Promise<void> {
  await fireEvent.click(screen.getByRole("button", { name: "Documents" }));
}

async function openSearchByMeaningSettings(): Promise<HTMLElement> {
  await fireEvent.click(screen.getByRole("button", { name: "Settings" }));
  const settings = await screen.findByRole("main", { name: "Settings" });
  await fireEvent.click(within(settings).getByRole("button", { name: "Search by meaning" }));
  return screen.findByRole("main", { name: "Settings" });
}

async function turnOnAndClose(): Promise<void> {
  render(App);
  await submitSearch("notes");
  const drawer = await openSearchByMeaning();
  await fireEvent.click(await within(drawer).findByRole("button", { name: "Turn on" }));
  expect(await within(drawer).findByText("Turning on")).toBeTruthy();
  await closeSettings();
}

it.each([
  { embedded: false, bytes: localOff.download_bytes },
  { embedded: true, bytes: localOff.download_bytes },
  { embedded: false, bytes: 0 },
])(
  "turns on search by meaning and restarts from the search hint (embedded: $embedded, bytes: $bytes)",
  async ({ embedded, bytes }) => {
    vi.stubGlobal("__KENN_EMBEDDED_KENN_LINKS__", embedded);
    let status: unknown = { ...localOff, download_bytes: bytes };
    const harness = searchWithMeaningOff({
      status: () => status,
      plan: () => ({ ...localPlan, download_bytes: bytes }),
      apply: () => {
        status = localSaved;
        const skipped = [
          {
            path: "/Reports/scan.pdf",
            code: "document_chars_exceeded",
            failure_characters: 131900,
            failure_character_limit: 100000,
          },
          { path: "/Reports/lost.pdf", code: "operator_required" },
          { path: "/Reports/slow.pdf", code: "retry_wait" },
        ];
        return Promise.resolve(Response.json({ ...localPlan, skipped }));
      },
    });
    render(App);
    await submitSearch("notes");
    const hint = await meaningHint();
    if (bytes)
      expect(
        await within(hint).findByText(/Downloads 290 MB once\. Turning it on restarts Docbank/),
      ).toBeTruthy();

    await fireEvent.click(await within(hint).findByRole("button", { name: "Turn on" }));
    await within(hint).findByText("Restarting");
    expect(
      within(hint).getByText(
        "/Reports/scan.pdf: The text is 131,900 characters. This profile allows 100,000.",
        { exact: false },
      ),
    ).toBeTruthy();
    expect(
      within(hint).getByText(
        "/Reports/lost.pdf: Docbank couldn't finish converting this file. " +
          "To try again, select the file, then Extract text. The provider may process it twice. " +
          "If it still isn't converted, check the daemon log and add a re-exported copy.",
      ),
    ).toBeTruthy();
    expect(
      within(hint).getByText(
        "/Reports/slow.pdf: Docbank hasn't finished processing this file and will keep trying.",
      ),
    ).toBeTruthy();
    await waitFor(() =>
      expect(harness.restarts).toEqual([{ open_window: !embedded, when_idle: true }]),
    );
    expect(harness.localSetups).toHaveLength(1);
    expect(within(hint).queryByRole("button", { name: "Restart Docbank" })).toBeNull();
    expect(screen.queryByRole("main", { name: "Settings" })).toBeNull();
  },
);

const localOn = { ...localOff, active: true, provider: "local", download_bytes: 0 };

it("turns off search by meaning and restarts", async () => {
  let status: unknown = localOn;
  const harness = searchWithMeaningOff({
    status: () => status,
    enabled: () => {
      status = { ...localOn, restart_required: true };
      return Response.json({ restart_required: true });
    },
  });
  render(App);
  await submitSearch("notes");
  const settings = await openSearchByMeaningSettings();
  await fireEvent.click(await within(settings).findByRole("button", { name: "Turn off" }));
  expect(await within(settings).findByText("Restarting")).toBeTruthy();
  await waitFor(() => expect(harness.restarts).toEqual([{ open_window: true, when_idle: true }]));
  expect(harness.localSwitches).toEqual([{ enabled: false }]);
  expect(within(settings).queryByRole("button", { name: "Turn off" })).toBeNull();
});

it("keeps a failed Turn off's error without restarting", async () => {
  const harness = searchWithMeaningOff({
    status: () => localOn,
    enabled: () => Response.json({ detail: "Couldn't save" }, { status: 500 }),
  });
  render(App);
  await submitSearch("notes");
  const settings = await openSearchByMeaningSettings();
  await fireEvent.click(await within(settings).findByRole("button", { name: "Turn off" }));
  expect((await within(settings).findByRole("alert")).textContent).toBe("Couldn't save");
  // A status read would report search still on and clear the error.
  await act(() => new Promise((resolve) => setTimeout(resolve)));
  expect(within(settings).getByRole("alert").textContent).toBe("Couldn't save");
  expect(within(settings).getByRole("button", { name: "Turn off" })).toBeTruthy();
  expect(harness.restarts).toEqual([]);
});

it("turns search by meaning back on from the search hint without setting it up again", async () => {
  const turnedOff = {
    ...localOff,
    state: "off",
    reason: "turned_off",
    provider: "configured",
    download_bytes: 0,
  };
  let status: unknown = turnedOff;
  const harness = searchWithMeaningOff({
    status: () => status,
    plan: () => {
      throw new Error("Turn on must not plan a setup");
    },
    enabled: () => {
      status = localSaved;
      return Response.json({ restart_required: true });
    },
  });
  render(App);
  await submitSearch("notes");
  const view = await meaningHint();
  expect(
    await within(view).findByText(/No\s+download\s+needed\. Turning it on restarts Docbank/),
  ).toBeTruthy();
  await fireEvent.click(await within(view).findByRole("button", { name: "Turn on" }));
  await waitFor(() => expect(harness.restarts).toEqual([{ open_window: true, when_idle: true }]));
  expect(harness.localSwitches).toEqual([{ enabled: true }]);
  expect(harness.localSetups).toEqual([]);
});

it("offers Restart when a running import stops the automatic restart", async () => {
  let status: unknown = localOff;
  let restarts = 0;
  const harness = searchWithMeaningOff({
    status: () => status,
    apply: () => {
      status = localSaved;
      return Promise.resolve(Response.json(localPlan));
    },
    restart: () =>
      ++restarts === 1
        ? Response.json(
            { code: "work_running", detail: "An import or export is running." },
            { status: 409 },
          )
        : Response.json({ open_window: false }, { status: 202 }),
  });
  render(App);
  await submitSearch("notes");
  const hint = await meaningHint();
  await fireEvent.click(await within(hint).findByRole("button", { name: "Turn on" }));
  expect(await within(hint).findByText("An import or export is running.")).toBeTruthy();
  await fireEvent.click(within(hint).getByRole("button", { name: "Restart Docbank" }));
  expect(
    await within(hint).findByText("Restarting. Reload this page and sign in again."),
  ).toBeTruthy();
  expect(harness.restarts).toEqual([{ open_window: true, when_idle: true }, { open_window: true }]);
});

it("asks before setup can send files to a service the vault already uses", async () => {
  const hop = (trust_boundary: string, ultimate_processor: string, endpoint: string) => ({
    trust_boundary,
    runtime_disclosure: { ultimate_processor, endpoint },
  });
  const harness = searchWithMeaningOff({
    status: () => localOff,
    plan: () => ({
      ...localPlan,
      flow: [
        hop("hosted_provider", "Docling", "https://docling.example"),
        hop("operator_network", "kit-embed", "managed://kit-embed/auto"),
        hop("local_process", "docbank", "in-process"),
      ],
    }),
  });
  render(App);
  await submitSearch("notes");
  const hint = await meaningHint();
  await fireEvent.click(await within(hint).findByRole("button", { name: "Turn on" }));
  let dialog = await screen.findByRole("dialog", {
    name: "Let Docbank use these services?",
  });
  expect(
    within(dialog).getByText(
      "This vault's setup also uses Docling (https://docling.example). " +
        "Docbank can send your files and searches there.",
    ),
  ).toBeTruthy();
  await fireEvent.click(within(dialog).getByRole("button", { name: "Cancel" }));
  const again = await within(hint).findByRole("button", { name: "Turn on" });
  expect(harness.localSetups).toHaveLength(0);

  await fireEvent.click(again);
  dialog = await screen.findByRole("dialog", {
    name: "Let Docbank use these services?",
  });
  await fireEvent.click(within(dialog).getByRole("button", { name: "Turn on" }));
  await waitFor(() => expect(harness.localSetups).toHaveLength(1));
});

it.each([false, true])("asks again when the download grew (refresh: %s)", async (refresh) => {
  let status: unknown = { ...localOff, download_bytes: 0 };
  let reads = 0;
  let releasePlan: (plan: typeof localPlan) => void = () => {};
  const pendingPlan = new Promise<typeof localPlan>((resolve) => (releasePlan = resolve));
  const harness = searchWithMeaningOff({
    status: () => {
      reads++;
      return status;
    },
    plan: () => pendingPlan,
  });
  render(App);
  await submitSearch("notes");
  const hint = await meaningHint();
  expect(await within(hint).findByText(/Already on this computer/)).toBeTruthy();
  await fireEvent.click(within(hint).getByRole("button", { name: "Turn on" }));
  expect(await within(hint).findByText(/Turning on search by meaning/)).toBeTruthy();
  if (refresh) {
    status = localOff;
    await submitSearch("notes again");
    await waitFor(() => expect(reads).toBeGreaterThanOrEqual(2));
  }
  releasePlan(localPlan);
  const currentHint = await meaningHint();
  await waitFor(() =>
    expect(within(currentHint).queryByText(/Turning on search by meaning/)).toBeNull(),
  );
  expect(harness.localSetups).toHaveLength(0);
  expect(
    await within(currentHint).findByText(/Downloads 290 MB once\. Turning it on restarts Docbank/),
  ).toBeTruthy();
  await fireEvent.click(within(currentHint).getByRole("button", { name: "Turn on" }));
  await waitFor(() => expect(harness.localSetups).toHaveLength(1));
});

it("waits for the upload drawer to close before restarting after setup", async () => {
  vi.spyOn(VerifiedUploadChannel.prototype, "connect").mockResolvedValue();
  let finishUpload!: () => void;
  const uploadFile = vi.spyOn(VerifiedUploadChannel.prototype, "uploadFile").mockImplementation(
    (_parent, file, hash) =>
      new Promise((resolve) => {
        finishUpload = () =>
          resolve({
            status: "added",
            computed_hash: hash,
            computed_size: file.size,
            node: node(3, file.name, baseVersion) as Node,
          });
      }),
  );
  let status: unknown = localOff;
  let finishSetup = () => {};
  const harness = searchWithMeaningOff({
    status: () => status,
    apply: () =>
      new Promise((resolve) => {
        finishSetup = () => {
          status = localSaved;
          resolve(Response.json(localPlan));
        };
      }),
  });
  render(App);
  await submitSearch("notes");
  const hint = await meaningHint();
  await fireEvent.click(await within(hint).findByRole("button", { name: "Turn on" }));
  await waitFor(() => expect(harness.localSetups).toHaveLength(1));

  // Setup is still downloading: go back to the folder and upload into it.
  await fireEvent.click(screen.getByRole("button", { name: "All files" }));
  await fireEvent.click(await screen.findByRole("button", { name: "Add" }));
  await fireEvent.click(await screen.findByRole("menuitem", { name: "Upload files" }));
  const drawer = await screen.findByRole("dialog", {
    name: "Upload documents",
  });
  await fireEvent.change(within(drawer).getByLabelText("Choose local files"), {
    target: { files: [new File(["a"], "a.txt")] },
  });
  await fireEvent.click(within(drawer).getByRole("button", { name: "Upload 1 file" }));
  await waitFor(() => expect(uploadFile).toHaveBeenCalled());
  finishSetup();
  await act(() => new Promise((resolve) => setTimeout(resolve)));
  expect(harness.restarts).toEqual([]);

  finishUpload();
  await within(drawer).findByText("Added");
  expect(harness.restarts).toEqual([]);
  await fireEvent.click(within(drawer).getByRole("button", { name: "Close upload documents" }));
  await waitFor(() => expect(harness.restarts).toEqual([{ open_window: true, when_idle: true }]));
});

it("hides Turn on while a later search's read is pending", async () => {
  let release: () => void = () => {};
  let reads = 0;
  searchWithMeaningOff({
    status: async () => {
      if (reads++ === 1) return new Promise((resolve) => (release = () => resolve(localOff)));
      return localOff;
    },
  });
  render(App);
  await submitSearch("notes");
  expect(await within(await meaningHint()).findByRole("button", { name: "Turn on" })).toBeTruthy();

  await submitSearch("notes again");
  await waitFor(() => expect(reads).toBe(2));
  const hint = await meaningHint();
  expect(await within(hint).findByText("Search by meaning is off")).toBeTruthy();
  expect(within(hint).queryByRole("button", { name: "Turn on" })).toBeNull();
  release();
  expect(await within(hint).findByRole("button", { name: "Turn on" })).toBeTruthy();
});

it("keeps the hint usable after leaving Settings during a status read", async () => {
  let release: () => void = () => {};
  let reads = 0;
  searchWithMeaningOff({
    status: async () => {
      if (reads++ < 2) await new Promise<void>((resolve) => (release = resolve));
      return localOff;
    },
  });
  render(App);
  await submitSearch("notes");
  await waitFor(() => expect(reads).toBe(1));
  await openSearchByMeaning();
  await waitFor(() => expect(reads).toBe(2));
  await closeSettings();
  release();
  const hint = await meaningHint();
  expect(await within(hint).findByRole("button", { name: "Turn on" })).toBeTruthy();
});

it("shows the read error rather than Restart when no restart is pending and the re-read fails", async () => {
  let status: unknown = localSaved;
  searchWithMeaningOff({
    status: () => status,
    restart: () =>
      Response.json(
        { code: "restart_not_required", detail: "No restart is required." },
        { status: 409 },
      ),
  });
  render(App);
  await submitSearch("notes");
  const hint = await meaningHint();
  const restart = await within(hint).findByRole("button", {
    name: "Restart Docbank",
  });
  status = Response.json({ detail: "Daemon busy" }, { status: 503 });
  await fireEvent.click(restart);
  expect(await within(hint).findByText("Daemon busy")).toBeTruthy();
  expect(within(hint).queryByRole("button", { name: "Restart Docbank" })).toBeNull();
  expect(within(hint).queryByRole("button", { name: "Turn on" })).toBeNull();

  status = localOff;
  await fireEvent.click(within(hint).getByRole("button", { name: "Try again" }));
  expect(await within(hint).findByRole("button", { name: "Turn on" })).toBeTruthy();
});

it("guides a reload instead of offering Turn on when search by meaning is already on", async () => {
  searchWithMeaningOff({ status: () => ({ ...localOff, active: true }) });
  render(App);
  await submitSearch("notes");
  const hint = await meaningHint();
  expect(await within(hint).findByText(/Reload this page/)).toBeTruthy();
  expect(within(hint).queryByRole("button", { name: "Turn on" })).toBeNull();
});

it("keeps setup running across Settings visits", async () => {
  let status: unknown = localOff;
  let applied: (response: Response) => void = () => {};
  const harness = searchWithMeaningOff({
    status: () => status,
    apply: () => new Promise((resolve) => (applied = resolve)),
  });
  await turnOnAndClose();
  expect(harness.localSetups).toEqual([
    { server: "auto", plan_fingerprint: localPlan.fingerprint, consent: true },
  ]);
  let drawer = await openSearchByMeaning();
  expect(await within(drawer).findByText("Turning on")).toBeTruthy();
  await closeSettings();

  status = localSaved;
  applied(Response.json(localPlan));
  await submitSearch("notes again");
  drawer = await openSearchByMeaningSettings();
  expect(await within(drawer).findByText("Restarting")).toBeTruthy();
  expect(within(drawer).queryByRole("button", { name: "Turn on" })).toBeNull();
  expect(harness.localSetups).toHaveLength(1);
  await closeSettings();
  expect(harness.legacyCalls()).toBe(2);
});

it.each([
  ["On", { ...localOff, active: true, provider: "local", download_bytes: 0 }],
  ["Restart required", localSaved],
])("shows a failed setup on return until status reads %s", async (text, fixed) => {
  let status: unknown = localOff;
  let applied: (response: Response) => void = () => {};
  searchWithMeaningOff({
    status: () => status,
    apply: () => new Promise((resolve) => (applied = resolve)),
  });
  await turnOnAndClose();
  applied(Response.json({ detail: "Download failed" }, { status: 502 }));
  let drawer = await openSearchByMeaning();
  expect((await within(drawer).findByRole("alert")).textContent).toBe("Download failed");
  expect(
    await within(drawer).findByText(/^Downloads 290 MB once, shared by all Kenn apps/),
  ).toBeTruthy();
  await closeSettings();

  status = fixed;
  drawer = await openSearchByMeaning();
  expect(await within(drawer).findByText(text)).toBeTruthy();
  expect(within(drawer).queryByRole("alert")).toBeNull();
});

it("shows a failed status read in Settings after a failed setup", async () => {
  let status: unknown = localOff;
  searchWithMeaningOff({
    status: () => status,
    apply: () => {
      status = Response.json({ detail: "Daemon busy" }, { status: 503 });
      return Promise.resolve(Response.json({ detail: "Download failed" }, { status: 502 }));
    },
  });
  render(App);
  await submitSearch("notes");
  const drawer = await openSearchByMeaning();
  await fireEvent.click(await within(drawer).findByRole("button", { name: "Turn on" }));
  expect(await within(drawer).findByText("Daemon busy")).toBeTruthy();
  expect(await within(drawer).findByText("Download failed")).toBeTruthy();
});

it("keeps the restart step after setup when the status read fails", async () => {
  let status: unknown = localOff;
  searchWithMeaningOff({ status: () => status });
  render(App);
  await submitSearch("notes");
  let drawer = await openSearchByMeaning();
  await fireEvent.click(await within(drawer).findByRole("button", { name: "Turn on" }));
  expect(await within(drawer).findByText("Restarting")).toBeTruthy();
  await closeSettings();

  status = Response.json({ detail: "Daemon busy" }, { status: 503 });
  drawer = await openSearchByMeaningSettings();
  expect(await within(drawer).findByText("Daemon busy")).toBeTruthy();
  expect(within(drawer).getByText("Restarting")).toBeTruthy();
});

it.each(["reading status", "turning on"])(
  "hands a rejected session to sign-in while %s",
  async (step) => {
    searchWithMeaningOff({
      status: () => (step === "reading status" ? new Response("{}", { status: 401 }) : localOff),
      apply: () => Promise.resolve(new Response("{}", { status: 401 })),
    });
    render(App);
    await submitSearch("notes");
    if (step === "turning on")
      await fireEvent.click(
        await within(await meaningHint()).findByRole("button", {
          name: "Turn on",
        }),
      );
    expect(await screen.findByText(/browser session expired or was rejected/)).toBeTruthy();
    expect(screen.queryByRole("main", { name: "Settings" })).toBeNull();
  },
);

it("reports a failed legacy GET fallback after a processing failure", async () => {
  const failure = vi.spyOn(actions, "reportFailure").mockImplementation(() => {});
  const file = node(2, "fallback.txt", baseVersion);
  const harness = installHarness({
    profiles: [rerankingProfile],
    files: [file],
    baseReport: report("hybrid", []),
    baseSearchStatus: 500,
    legacySearchStatus: 500,
    tagSearch: nameHits(file),
  });
  render(App);
  await screen.findAllByText("fallback.txt");
  await fireEvent.click(screen.getByRole("checkbox", { name: "Rerank results" }));
  await submitSearch("fallback");
  await waitFor(() => expect(screen.getByRole("alert").textContent).toContain("HTTP 500"));
  expect(harness.postBodies).toHaveLength(1);
  expect(
    harness.fetchMock.mock.calls.filter(([input]) => String(input).startsWith("/api/v1/search?"))
      .length,
  ).toBe(1);
  expect(failure).toHaveBeenCalledExactlyOnceWith("short-lived", "search", expect.any(Error));
});

it("does not fall back to GET after a processing 401", async () => {
  const file = node(2, "unauthorized.txt", baseVersion);
  const harness = installHarness({
    profiles: [embeddingProfile],
    files: [file],
    baseReport: report("hybrid", []),
    baseSearchStatus: 401,
  });
  render(App);
  await screen.findAllByText("unauthorized.txt");
  await submitSearch("unauthorized");
  await screen.findByText("Open your Docbank");
  expect(
    harness.fetchMock.mock.calls.filter(([input]) => String(input).startsWith("/api/v1/search?"))
      .length,
  ).toBe(0);
});

it("ignores an aborted natural search completion", async () => {
  const file = node(2, "stale.txt", baseVersion);
  const harness = installHarness({
    profiles: [embeddingProfile],
    files: [file],
    baseReport: report("hybrid", [result(file, 1, "current excerpt")]),
    basePending: true,
  });
  render(App);
  await screen.findAllByText("stale.txt");
  await submitSearch("old query");
  await waitFor(() => expect(harness.postBodies).toHaveLength(1));
  await submitSearch("new query");
  await screen.findByText("current excerpt");
  harness.resolveBase(Response.json(report("hybrid", [result(file, 1, "stale excerpt")])));
  await new Promise((resolve) => setTimeout(resolve, 0));
  expect(screen.queryByText("stale excerpt")).toBeNull();
  const nameRequests = harness.fetchMock.mock.calls.filter(([input]) =>
    String(input).startsWith("/api/v1/search?"),
  );
  expect(nameRequests).toHaveLength(1);
  expect(new URL(String(nameRequests[0][0]), "https://example.com").searchParams.get("q")).toBe(
    "new query",
  );
});

it("shows why natural search controls could not load instead of the off hint", async () => {
  const file = node(2, "report.txt", baseVersion);
  const options: HarnessOptions = {
    profiles: [],
    profilesStatus: 503,
    files: [file],
    baseReport: report("lexical", []),
    tagSearch: {
      hits: [{ node: file, path: file.path, match: "content" }],
      limit: 1000,
    },
  };
  installHarness(options);
  render(App);
  expect(await screen.findByText(/Natural-language search unavailable.*503/)).toBeTruthy();
  await submitSearch("report");
  await screen.findByText("/report.txt");
  expect(screen.queryByText(/Search by meaning is off/)).toBeNull();
  const banner = screen
    .getByText(/Natural-language search unavailable/)
    .closest(".banner") as HTMLElement;
  options.profilesStatus = undefined;
  await fireEvent.click(within(banner).getByRole("button", { name: "Try again" }));
  await waitFor(() => expect(screen.queryByText(/Natural-language search unavailable/)).toBeNull());
});

it.each([500, 401])(
  "handles node lookup failures without a Names and text fallback (%i)",
  async (status) => {
    const good = node(2, "available.txt", baseVersion);
    const bad = node(3, "unavailable.txt", rerankedVersion);
    const harness = installHarness({
      profiles: [rerankingProfile],
      files: [good, bad],
      nodeFailure: { id: bad.id, status },
      baseReport: report("hybrid", [
        result(good, 1, "available excerpt"),
        result(bad, 2, "unavailable excerpt"),
      ]),
    });
    render(App);
    await screen.findByRole("checkbox", { name: "Rerank results" });
    await submitSearch("annual report");
    if (status === 401) {
      await screen.findByText(/browser session expired or was rejected/);
    } else {
      await screen.findByText("available excerpt");
      expect(screen.queryByText("unavailable excerpt")).toBeNull();
      expect(screen.getByRole("alert").textContent).toBe(
        "Some matching documents couldn't be loaded. Search again to retry.",
      );
      expect(screen.getByRole("combobox", { name: "Search syntax: Plain words" })).toBeTruthy();
    }
    expect(harness.legacyCalls()).toBe(status === 401 ? 0 : 1);
    expect(screen.queryByText(/Natural-language search unavailable/)).toBeNull();
  },
);

it("reruns automatic search when reranking changes", async () => {
  const file = node(2, "report.txt", baseVersion);
  const options: HarnessOptions = {
    profiles: [rerankingProfile],
    files: [file],
    baseReport: report("hybrid", [result(file, 1, "auto excerpt")]),
  };
  const harness = installHarness(options);
  render(App);
  await screen.findByRole("combobox", { name: "Search syntax: Plain words" });
  await submitSearch("annual report");
  await screen.findByText("auto excerpt");
  expect(harness.postBodies.at(-1)?.mode).toBe("hybrid");
  options.rerankReport = rerankedReport(file, "reranked excerpt");

  const fetchMock = vi.mocked(globalThis.fetch);
  const original = fetchMock.getMockImplementation()!;
  let release!: () => void;
  const held = new Promise<void>((resolve) => (release = resolve));
  fetchMock.mockImplementation(async (input, init) => {
    await held;
    return original(input, init);
  });
  await fireEvent.click(screen.getByRole("checkbox", { name: "Rerank results" }));
  await waitFor(() => expect(screen.getByRole("status", { name: "Loading vault" })).toBeTruthy());
  release();

  await screen.findByText("reranked excerpt");
  expect(harness.postBodies.at(-1)?.rerank).toBe(true);
  await fireEvent.click(screen.getByRole("checkbox", { name: "Rerank results" }));
  await screen.findByText("auto excerpt");
  expect(harness.postBodies.at(-1)?.rerank).toBeUndefined();
});

it("preserves the chosen sort on a natural search refresh", async () => {
  const first = node(2, "zebra.txt", baseVersion);
  const second = node(3, "alpha.txt", rerankedVersion);
  const harness = installHarness({
    profiles: [embeddingProfile],
    files: [first, second],
    baseReport: report("hybrid", [
      result(first, 1, "first excerpt"),
      result(second, 2, "second excerpt"),
    ]),
  });
  render(App);
  await screen.findByRole("combobox", { name: "Search syntax: Plain words" });
  await submitSearch("annual report");
  await screen.findByText("first excerpt");
  await fireEvent.click(screen.getByRole("button", { name: "Document" }));
  expect(screen.getByRole("columnheader", { name: "Document" }).getAttribute("aria-sort")).toBe(
    "ascending",
  );
  await fireEvent.click(screen.getByRole("button", { name: "Refresh current view" }));
  await waitFor(() => expect(harness.postBodies).toHaveLength(2));
  await waitFor(() => expect(screen.getByRole("button", { name: "Move to trash" })).toBeTruthy());
  expect(
    (await screen.findByRole("columnheader", { name: "Document" })).getAttribute("aria-sort"),
  ).toBe("ascending");
});

it("reports explicit file opens and leaves navigation silent", async () => {
  const action = vi.spyOn(actions, "reportAction").mockImplementation(() => {});
  const file = node(2, "report.txt", baseVersion);
  const folder = { ...node(3, "folder", rerankedVersion), kind: "dir" };
  installHarness({
    profiles: [],
    files: [file, node(4, "second.txt", rerankedVersion), folder],
    baseReport: report("lexical", []),
  });
  render(App);
  await screen.findAllByText("report.txt");
  expect(action).not.toHaveBeenCalled();
  await fireEvent.click(document.querySelector('tr[data-node-id="4"]')!);
  expect(action).toHaveBeenCalledOnce();
  expect(action).toHaveBeenCalledWith("short-lived", "document_opened");
  action.mockClear();
  await fireEvent.keyDown(window, { key: "k" });
  await waitFor(() =>
    expect(document.querySelector('tr[data-node-id="2"]')?.getAttribute("aria-selected")).toBe(
      "true",
    ),
  );
  expect(action).not.toHaveBeenCalled();
  await fireEvent.keyDown(document.querySelector('tr[data-node-id="4"]')!, {
    key: "Enter",
  });
  expect(action).toHaveBeenCalledOnce();
  expect(action).toHaveBeenCalledWith("short-lived", "document_opened");
  action.mockClear();
  const row = document.querySelector('tr[data-node-id="4"]')!;
  await fireEvent.click(row, { detail: 1 });
  await fireEvent.click(row, { detail: 2 });
  await fireEvent.dblClick(row, { detail: 2 });
  expect(action).toHaveBeenCalledOnce();
  expect(action).toHaveBeenCalledWith("short-lived", "document_opened");
  action.mockClear();
  await fireEvent.dblClick(document.querySelector('tr[data-node-id="3"]')!);
  await waitFor(() => expect(document.querySelector('tr[data-node-id="2"]')).toBeNull());
  expect(action).not.toHaveBeenCalled();
});

it("returns to automatic meaning search with the typed draft when plain words is selected", async () => {
  const file = node(2, "report.txt", baseVersion);
  const harness = installHarness({
    profiles: [rerankingProfile],
    files: [file],
    baseReport: report("hybrid", [result(file, 1, "report excerpt")]),
  });
  render(App);
  await screen.findByRole("checkbox", { name: "Rerank results" });
  await submitSearch("annual report");
  await screen.findByText("report excerpt");
  await fireEvent.click(screen.getByRole("combobox", { name: "Search syntax: Plain words" }));
  await fireEvent.click(screen.getByRole("option", { name: "Query syntax" }));
  await screen.findByRole("region", { name: "Frozen query results" });
  await draftSearch("revised report");
  await fireEvent.click(screen.getByRole("combobox", { name: "Search syntax: Query syntax" }));
  await fireEvent.click(screen.getByRole("option", { name: "Plain words" }));
  await waitFor(() =>
    expect(harness.postBodies.at(-1)).toMatchObject({
      mode: "hybrid",
      query: "revised report",
    }),
  );
});

it.each(["previously displayed", "same"] as const)(
  "sorts the %s query from Advanced and supersedes any pending search",
  async (which) => {
    const small = { ...node(2, "small.txt", baseVersion), size: 10 };
    const large = { ...node(3, "large.txt", rerankedVersion), size: 500 };
    const harness = installHarness({
      profiles: [embeddingProfile],
      files: [small, large],
      baseReport: report("hybrid", [
        result(small, 1, "small excerpt"),
        result(large, 2, "large excerpt"),
      ]),
    });
    let resolvePending!: (response: Response) => void;
    const pending = new Promise<Response>((resolve) => {
      resolvePending = resolve;
    });
    const fetch = harness.fetchMock.getMockImplementation()!;
    render(App);
    if (which === "previously displayed") {
      await submitSearch("query A");
      await screen.findByText("small excerpt");
    }
    const pendingSearch = vi.fn(() => {
      harness.fetchMock.mockImplementation(fetch);
      return pending;
    });
    harness.fetchMock.mockImplementation((input, init) => {
      if (String(input) === "/api/v1/search") return pendingSearch();
      return fetch(input, init);
    });
    await submitSearch("query B");
    await waitFor(() => expect(pendingSearch).toHaveBeenCalledOnce());
    const query = which === "previously displayed" ? "query A" : "query B";
    await draftSearch(query);
    await draftDescendingSort("Size");
    await fireEvent.click(screen.getByRole("button", { name: "Search" }));
    await act(async () => {
      resolvePending(Response.json(report("hybrid", [result(small, 1, "stale excerpt")])));
      await pending;
    });
    await waitFor(() =>
      expect(harness.postBodies.at(-1)).toMatchObject({
        mode: "hybrid",
        query,
      }),
    );
    await waitFor(() =>
      expect(screen.queryByRole("dialog", { name: "Filters and sort" })).toBeNull(),
    );
    expect(screen.queryByRole("region", { name: "Frozen query results" })).toBeNull();
    expect(
      harness.fetchMock.mock.calls.some(([url]) => String(url) === "/api/v1/workspace/queries"),
    ).toBe(false);
    await waitFor(() => {
      expect(screen.getByText("small excerpt")).toBeTruthy();
      expect(screen.queryByText("stale excerpt")).toBeNull();
      expect((searchBox() as HTMLInputElement).value).toBe(query);
      expect(screen.getByRole("columnheader", { name: "Size" }).getAttribute("aria-sort")).toBe(
        "descending",
      );
      const rows = screen.getAllByRole("row").filter((row) => row.textContent?.includes("txt"));
      expect(rows[0].textContent).toContain("large.txt");
    });
  },
);

it.each(["unrun edit", "failed search"])(
  "Cancel restores the applied meaning search after an Advanced %s",
  async (state) => {
    const file = node(2, "report.txt", baseVersion);
    const harness = installHarness({
      profiles: [embeddingProfile],
      files: [file],
      baseReport: report("hybrid", [result(file, 1, "applied meaning result")]),
    });
    const fetch = harness.fetchMock.getMockImplementation()!;
    harness.fetchMock.mockImplementation((input, init) => {
      if (String(input) === "/api/v1/workspace/queries")
        return Promise.resolve(
          Response.json(
            {
              code: "snapshot_unavailable",
              detail: "query snapshot did not finish within its resource budget",
            },
            { status: 503 },
          ),
        );
      return fetch(input, init);
    });
    render(App);
    await submitSearch("annual report");
    await screen.findByText("applied meaning result");
    await fireEvent.click(screen.getByRole("button", { name: "Filter" }));
    await fireEvent.input(screen.getByLabelText("Filters JSON"), {
      target: { value: '{"size_min":10}' },
    });
    await draftSearch("unfinished draft");
    if (state === "failed search") {
      await fireEvent.click(screen.getByRole("button", { name: "Search" }));
      await screen.findAllByText("query snapshot did not finish within its resource budget");
    }
    await fireEvent.click(screen.getByRole("button", { name: "Discard" }));
    await screen.findByText("applied meaning result");
    expect((searchBox() as HTMLInputElement).value).toBe("annual report");
    expect(harness.postBodies).toHaveLength(1);
    expect(location.hash).toBe("");
    await fireEvent.click(screen.getByRole("button", { name: "Filter" }));
    expect((screen.getByLabelText("Filters JSON") as HTMLTextAreaElement).value).toBe("{}");
    expect(
      screen.queryByText("query snapshot did not finish within its resource budget"),
    ).toBeNull();
  },
);

it("filtered search walkthrough reaches accepted results", async () => {
  const file = node(2, "report.txt", baseVersion);
  const harness = installHarness({
    profiles: [embeddingProfile],
    files: [file],
    snapshotRows: [
      {
        node_id: file.id,
        content_version_id: baseVersion,
        blob_hash: file.blob_hash,
        size: 32,
        revision: 1,
        name: "report.txt",
        path: "/report.txt",
        mime_type: "text/plain",
        media_family: "text",
        modified_at: "2026-09-21T00:00:00Z",
        sort_key: "/report.txt",
        tags: [],
        collection_ids: [],
      },
    ],
    baseReport: report("hybrid", [result(file, 1, "report excerpt")]),
  });
  render(App);
  await submitSearch("annual report");
  await screen.findByText("report excerpt");
  expect(screen.queryByText("Filters search names and text only.")).toBeNull();
  await fireEvent.click(screen.getByRole("button", { name: "Filter" }));
  await fireEvent.input(screen.getByLabelText("Filters JSON"), {
    target: { value: '{"size_min":10}' },
  });
  await screen.findByRole("status", { name: "Query valid" });
  await fireEvent.click(screen.getByRole("button", { name: "Search" }));
  await waitFor(() =>
    expect(screen.queryByRole("dialog", { name: "Filters and sort" })).toBeNull(),
  );
  const results = await screen.findByRole("region", {
    name: "Frozen query results",
  });
  expect(within(results).getByText("report.txt")).toBeTruthy();
  expect(await screen.findByText("Filters search names and text only.")).toBeTruthy();
  expect(
    harness.fetchMock.mock.calls.some(([url]) => String(url) === "/api/v1/workspace/queries"),
  ).toBe(true);
  await fireEvent.click(screen.getByRole("button", { name: "Filter" }));
  await fireEvent.input(screen.getByLabelText("Filters JSON"), {
    target: { value: "{}" },
  });
  await fireEvent.click(screen.getByRole("button", { name: "Search" }));
  await waitFor(() => expect(harness.postBodies).toHaveLength(2));
  expect(harness.postBodies[1]).toMatchObject({
    mode: "hybrid",
    query: "annual report",
  });
  await screen.findByText("report excerpt");
  expect(screen.queryByRole("region", { name: "Frozen query results" })).toBeNull();
  expect(screen.queryByRole("dialog", { name: "Filters and sort" })).toBeNull();
  expect(screen.queryByText("Filters search names and text only.")).toBeNull();
});

it.each([
  ["Advanced", false],
  ["top bar", false],
  ["Advanced", true],
  ["top bar", true],
])(
  "keeps table sorting after %s submits a sorted search, superseded=%s",
  async (submission, superseded) => {
    const small = { ...node(2, "small.txt", baseVersion), size: 10 };
    const large = { ...node(3, "large.txt", rerankedVersion), size: 500 };
    const harness = installHarness({
      profiles: [rerankingProfile],
      files: [small, large],
      baseReport: report("hybrid", [
        result(small, 1, "small excerpt"),
        result(large, 2, "large excerpt"),
      ]),
      rerankPending: true,
    });
    render(App);
    await submitSearch("first search");
    await screen.findByText("small excerpt");
    await fireEvent.click(screen.getByRole("checkbox", { name: "Rerank results" }));
    await draftSearch("second search");
    await draftDescendingSort("Size");
    if (submission === "Advanced")
      await fireEvent.click(screen.getByRole("button", { name: "Search" }));
    else {
      await fireEvent.keyDown(document.activeElement ?? document.body, {
        key: "Escape",
      });
      await fireEvent.submit(searchBox().closest("form")!);
    }
    await waitFor(() =>
      expect(harness.postBodies.at(-1)).toMatchObject({
        query: "second search",
        rerank: true,
      }),
    );
    expect(screen.getByRole("columnheader", { name: "Size" }).getAttribute("aria-sort")).toBe(
      "descending",
    );
    if (submission === "Advanced" && !superseded) {
      const rows = screen.getAllByRole("row").filter((row) => row.textContent?.includes("txt"));
      expect(rows[0].textContent).toContain("large.txt");
      expect(
        harness.fetchMock.mock.calls.some(([url]) => String(url) === "/api/v1/workspace/queries"),
      ).toBe(false);
    }
    if (superseded) {
      await submitSearch("newer search");
      await waitFor(() =>
        expect(harness.postBodies.at(-1)).toMatchObject({
          query: "newer search",
          rerank: true,
        }),
      );
    }
    await fireEvent.click(screen.getByRole("button", { name: "Document" }));
    harness.resolveRerank(
      Response.json(
        report(
          "hybrid",
          [result(small, 1, "reranked excerpt"), result(large, 2, "large excerpt")],
          { outcome: "applied", candidate_count: 2 },
        ),
      ),
    );
    await screen.findByText("reranked excerpt");
    expect(screen.getByRole("columnheader", { name: "Document" }).getAttribute("aria-sort")).toBe(
      "ascending",
    );
  },
);

it.each(["Advanced", "top bar"])(
  "runs a plain-word Document date sort through the snapshot from %s",
  async (submission) => {
    const older = node(3, "older.txt", rerankedVersion);
    const harness = installHarness({
      profiles: [embeddingProfile],
      files: [older],
      baseReport: report("hybrid", [result(older, 1, "ranked excerpt")]),
    });
    render(App);
    await submitSearch("annual report");
    await screen.findByText("ranked excerpt");
    await draftDescendingSort("Document date");
    if (submission === "Advanced") {
      await fireEvent.click(screen.getByRole("button", { name: "Search" }));
    } else {
      await fireEvent.keyDown(window, { key: "Escape" });
      await fireEvent.submit(searchBox().closest("form")!);
    }
    await screen.findByRole("region", { name: "Frozen query results" });
    const calls = harness.fetchMock.mock.calls.filter(
      ([url]) => String(url) === "/api/v1/workspace/queries",
    );
    expect(calls).toHaveLength(1);
    expect(JSON.parse(String(calls[0][1]?.body)).query).toMatchObject({
      text: "annual report",
      syntax: "simple",
      sort: { field: "document_date", direction: "desc" },
    });
    expect(harness.postBodies).toHaveLength(1);
  },
);

it.each(["top bar", "Advanced"])(
  "retains the sort draft after a failed search from %s",
  async (entry) => {
    const options = {
      profiles: [embeddingProfile],
      files: [node(2, "report.txt", baseVersion)],
      baseReport: report("hybrid", [
        result(node(2, "report.txt", baseVersion), 1, "report excerpt"),
      ]),
      baseSearchStatus: 0,
      legacySearchStatus: 0,
    };
    installHarness(options);
    render(App);
    await submitSearch("first search");
    await screen.findByText("report excerpt");
    options.baseSearchStatus = 500;
    options.legacySearchStatus = 500;
    await draftSearch("annual report");
    await fireEvent.click(screen.getByRole("button", { name: "Filter" }));
    await fireEvent.click(screen.getByRole("combobox", { name: "Sort by: Path" }));
    await fireEvent.click(screen.getByRole("option", { name: "Size" }));
    if (entry === "top bar") {
      await fireEvent.click(screen.getByRole("button", { name: "Filter" }));
      await submitSearch("annual report");
    } else {
      await fireEvent.click(screen.getByRole("button", { name: "Search" }));
    }
    await waitFor(() => expect(screen.getByRole("alert").textContent).toContain("HTTP 500"));
    if (!screen.queryByRole("dialog", { name: "Filters and sort" }))
      await fireEvent.click(screen.getByRole("button", { name: "Filter" }));
    expect(screen.getByRole("combobox", { name: "Sort by: Size" })).toBeTruthy();
  },
);

it("keeps the applied query and unapplied draft when the inspector removes the active tag", async () => {
  const file = node(2, "report.txt", baseVersion);
  const tag = { id: tagID, name: "reviewed", revision: 1, assignment_count: 1 };
  const tagSearch = {
    hits: [{ node: file, path: file.path }],
    limit: 1000,
    truncated: false,
    tag_id: tagID,
  };
  const harness = installHarness({
    profiles: [],
    files: [file],
    baseReport: report("lexical", []),
    tagSearch,
  });
  const fetch = harness.fetchMock.getMockImplementation()!;
  let removed = false;
  harness.fetchMock.mockImplementation((input, init) => {
    const url = String(input);
    if (url === `/api/v1/nodes/2/tags/${tagID}` && init?.method === "DELETE") {
      removed = true;
      tagSearch.hits = [];
      return Promise.resolve(
        Response.json({
          node: { ...file, revision: 2 },
          tag: { ...tag, revision: 2, assignment_count: 0 },
          changed: true,
        }),
      );
    }
    if (url.startsWith("/api/v1/nodes/2/tags?"))
      return Promise.resolve(
        Response.json({
          items: removed ? [] : [tag],
          total: removed ? 0 : 1,
          limit: 1000,
          offset: 0,
        }),
      );
    return fetch(input, init);
  });
  render(App);
  await screen.findAllByText("report.txt");
  await fireEvent.click(
    screen.getByRole("combobox", { name: "Browse or filter by tag: All tags" }),
  );
  await fireEvent.click(await screen.findByRole("option", { name: "reviewed (1)" }));
  await submitSearch("annual report");
  await screen.findByText("Search results");
  await screen.findByRole("button", { name: "Manage" });
  const search = searchBox();
  await fireEvent.input(search, { target: { value: "unfinished draft" } });
  await fireEvent.click(screen.getByRole("button", { name: "Manage" }));
  const dialog = await screen.findByRole("dialog", {
    name: "Manage tags for report.txt",
  });
  await fireEvent.click(await within(dialog).findByRole("button", { name: "Remove tag reviewed" }));
  await waitFor(() => expect(harness.legacyCalls()).toBe(2));
  const requests = harness.fetchMock.mock.calls.filter(([url]) =>
    String(url).startsWith("/api/v1/search?"),
  );
  const request = new URL(String(requests.at(-1)![0]), "https://example.com");
  expect(request.searchParams.get("q")).toBe("annual report");
  expect(request.searchParams.get("tag_id")).toBe(tagID);
  expect((search as HTMLInputElement).value).toBe("unfinished draft");
});

it.each(["names", "meaning", "frozen"])(
  "keeps unapplied drafts while trash and Undo refresh %s results",
  async (mode) => {
    const file = node(2, "report.txt", baseVersion);
    const harness = installHarness({
      profiles: mode === "meaning" ? [embeddingProfile] : [],
      files: [file],
      baseReport: report("hybrid", [result(file, 1, "report excerpt")]),
      tagSearch: {
        hits: [{ node: file, path: file.path }],
        limit: 1000,
        truncated: false,
      },
      snapshotRows: [
        {
          node_id: file.id,
          content_version_id: baseVersion,
          blob_hash: file.blob_hash,
          size: file.size,
          revision: file.revision,
          name: file.name,
          path: file.path,
          mime_type: file.mime_type,
          media_family: "text",
          modified_at: file.modified_at,
          sort_key: file.path,
          tags: [],
          collection_ids: [],
        },
      ],
    });
    const fetch = harness.fetchMock.getMockImplementation()!;
    harness.fetchMock.mockImplementation((input, init) => {
      const url = String(input);
      if (url === "/api/v1/nodes/2/trash")
        return Promise.resolve(
          Response.json({
            ...file,
            revision: 2,
            trashed_at: "2026-09-21T01:00:00Z",
          }),
        );
      if (url === "/api/v1/nodes/2/restore")
        return Promise.resolve(Response.json({ ...file, revision: 3 }));
      return fetch(input, init);
    });
    render(App);
    await screen.findByRole("combobox", { name: "Search syntax: Plain words" });
    await submitSearch("annual report");
    if (mode === "frozen") {
      await fireEvent.click(screen.getByRole("button", { name: "Filter" }));
      await fireEvent.input(screen.getByLabelText("Filters JSON"), {
        target: { value: '{"size_min":10}' },
      });
      await screen.findByRole("status", { name: "Query valid" });
      await fireEvent.click(screen.getByRole("button", { name: "Search" }));
      await screen.findByRole("region", { name: "Frozen query results" });
    }
    await screen.findByRole("button", { name: "Move to trash" });
    const search = searchBox();
    await fireEvent.input(search, { target: { value: "unfinished draft" } });
    await fireEvent.click(screen.getByRole("button", { name: "Filter" }));
    await fireEvent.input(screen.getByLabelText("Filters JSON"), {
      target: { value: '{"size_min":' },
    });
    await fireEvent.keyDown(document.activeElement ?? document.body, {
      key: "Escape",
    });
    for (const [action, count] of [
      ["Move to trash", 2],
      ["Undo", 3],
    ] as const) {
      await fireEvent.click(screen.getByRole("button", { name: action }));
      const frozenRequests = () =>
        harness.fetchMock.mock.calls.filter(([url]) => String(url) === "/api/v1/workspace/queries");
      await waitFor(() =>
        expect(
          mode === "frozen"
            ? frozenRequests().length
            : mode === "meaning"
              ? harness.postBodies.length
              : harness.legacyCalls(),
        ).toBe(count),
      );
      if (mode === "frozen") {
        const queries = frozenRequests().map(([, init]) => JSON.parse(String(init?.body)).query);
        expect(queries.at(-1)).toEqual(queries[0]);
        expect(queries.at(-1)).toMatchObject({
          text: "annual report",
          filters: { size_min: 10 },
        });
        expect(screen.getByRole("region", { name: "Frozen query results" })).toBeTruthy();
      } else if (mode === "meaning") expect(harness.postBodies.at(-1)?.query).toBe("annual report");
      else {
        const requests = harness.fetchMock.mock.calls.filter(([url]) =>
          String(url).startsWith("/api/v1/search?"),
        );
        expect(
          new URL(String(requests.at(-1)![0]), "https://example.com").searchParams.get("q"),
        ).toBe("annual report");
      }
      expect((search as HTMLInputElement).value).toBe("unfinished draft");
      await fireEvent.click(screen.getByRole("button", { name: "Filter" }));
      expect((screen.getByLabelText("Filters JSON") as HTMLTextAreaElement).value).toBe(
        '{"size_min":',
      );
      await fireEvent.keyDown(document.activeElement ?? document.body, {
        key: "Escape",
      });
    }
  },
);
it.each([
  [
    {
      state: "superseded",
      superseded_by: [
        { node_id: 3, path: "/leases/lease-2025.pdf" },
        { node_id: 4, path: "/leases/addenda/renewal.txt" },
      ],
    },
    "superseded by lease-2025.pdf, renewal.txt",
    "superseded by /leases/lease-2025.pdf, /leases/addenda/renewal.txt",
  ],
  [{ state: "expired", superseded_by: [] }, "expired", ""],
  [{ state: "not_yet_effective", superseded_by: [] }, "not yet effective", ""],
  [undefined, "", ""],
])("shows the validity reason for %j", async (validity, reason, title) => {
  const file = node(2, "lease-2024.pdf", baseVersion);
  installHarness({
    profiles: [
      {
        name: "private",
        fingerprint: "a".repeat(64),
        embedding_bindings: ["embed"],
      },
    ],
    files: [file],
    baseReport: report("hybrid", [{ ...result(file, 1, "renewal excerpt"), validity }]),
  });
  render(App);
  await screen.findAllByText(file.name);
  await submitSearch("renewal");
  const excerpt = await screen.findByText("renewal excerpt");
  const row = excerpt.closest("tr")!;
  if (reason) {
    const label = within(row).getByText(reason);
    if (title) expect(label.title).toBe(title);
  } else {
    expect(row.querySelector(".validity-reason")).toBeNull();
  }
});

it("records an empty natural search once and skips refreshes", async () => {
  const harness = installHarness({
    profiles: [
      {
        name: "private",
        fingerprint: "a".repeat(64),
        rendition: true,
        embedding_bindings: ["embed"],
      },
    ],
    files: [node(2, "existing.txt", baseVersion)],
    baseReport: report("hybrid", []),
  });
  render(App);
  await screen.findAllByText("existing.txt");
  await submitSearch("missing");
  await waitFor(() => expect(harness.misses).toHaveLength(1));
  expect(harness.misses[0]).toEqual({
    query: "missing",
    profile: "private",
    requested_mode: "hybrid",
    actual_mode: "hybrid",
  });
  await fireEvent.click(screen.getByRole("button", { name: "Refresh current view" }));
  await waitFor(() => expect(harness.postBodies).toHaveLength(2));
  expect(harness.misses).toHaveLength(1);
});

it("keeps a Sort by change run as a ranked search from the search box", async () => {
  const file = node(2, "report.txt", baseVersion);
  installHarness({
    profiles: [embeddingProfile],
    files: [file],
    baseReport: report("hybrid", [result(file, 1, "ranked excerpt")]),
  });
  render(App);
  const input = await screen.findByRole("searchbox", {
    name: "Search documents",
  });
  await fireEvent.input(input, { target: { value: "annual report" } });
  await draftDescendingSort("Size");
  await fireEvent.keyDown(window, { key: "Escape" });
  await fireEvent.submit(input.closest("form")!);
  await screen.findByText("ranked excerpt");
  await fireEvent.click(screen.getByRole("button", { name: "Clear search" }));
  await waitFor(() => expect(screen.queryByText("ranked excerpt")).toBeNull());
  await screen.findByRole("cell", { name: "report.txt" });
  expect(screen.getByRole("columnheader", { name: /Size/ }).getAttribute("aria-sort")).toBe(
    "descending",
  );
});

const uncoveredPDFs = "PDFs aren't covered by search by meaning yet.";
const unbuiltIndex = {
  title: "Conflict",
  status: 409,
  detail: "The search index needs building.",
  code: "index_unavailable",
};

it.each([
  [true, undefined],
  [true, unbuiltIndex],
  [false, unbuiltIndex],
])("says when the matcher search queries skips PDFs (%j, %j)", async (skips, problem) => {
  const file = node(2, "report.txt", baseVersion);
  const harness = installHarness({
    profiles: [
      {
        name: "private",
        fingerprint: "a".repeat(64),
        rendition: true,
        ...(skips && { pdf_skipping_bindings: ["e"] }),
        embedding_bindings: ["direct", "e"],
        query_embedding_bindings: ["e"],
      },
    ],
    files: [file],
    baseReport: report("hybrid", [result(file, 1, "needle excerpt")]),
    baseSearchProblem: problem,
  });
  const unbuilt = skips
    ? "Natural-language search unavailable: No active meaning search index. Showing names and text."
    : "Natural-language search unavailable: The search index needs building.. Showing names and text.";
  const notes = () => {
    expect(screen.queryAllByText(uncoveredPDFs)).toHaveLength(skips ? 1 : 0);
    expect(screen.queryAllByText(unbuilt)).toHaveLength(problem ? 1 : 0);
    // Both sentences share one notice.
    if (skips && problem) {
      expect(screen.getByText(unbuilt).closest('[role="status"]')).toBe(
        screen.getByText(uncoveredPDFs).closest('[role="status"]'),
      );
    }
  };
  render(App);
  await screen.findByRole("searchbox", { name: "Search documents" });
  await waitFor(() =>
    expect(harness.fetchMock).toHaveBeenCalledWith(
      "/api/v1/processing/profiles",
      expect.anything(),
    ),
  );
  await submitSearch("needle");
  await waitFor(() => expect(harness.postBodies.length).toBe(1));
  if (problem) await waitFor(() => expect(harness.legacyCalls()).toBe(1));
  else await screen.findByText("needle excerpt");
  await waitFor(notes);
});
