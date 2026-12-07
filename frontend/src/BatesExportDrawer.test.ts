import { readFileSync } from "node:fs";
import { afterEach, beforeEach, expect, it, vi } from "vite-plus/test";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/svelte";
import BatesExportDrawer from "./BatesExportDrawer.svelte";
import { batesRecipeSHA256, type BatesRecipe } from "./bates";
import { pageDigest } from "./pages.js";
import type { RedactionMask, RedactionPreparation } from "./generated/docbank.js";

// The daemon derives the reservation digest from the posted recipe.
async function recipeDigest(body: Record<string, unknown> | undefined): Promise<string> {
  return batesRecipeSHA256(body?.recipe as BatesRecipe);
}

const namespace = {
  namespace_id: "11111111-1111-4111-8111-111111111111",
  prefix: "ACME",
  suffix: "",
  padding: 6,
  created_at: "2026-09-21T00:00:00Z",
};
const snapshotID = "22222222-2222-4222-8222-222222222222";

beforeEach(() => {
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
});
afterEach(() => {
  cleanup();
  sessionStorage.clear();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  Reflect.deleteProperty(Element.prototype, "scrollIntoView");
});

function json(value: unknown, status = 200): Response {
  return new Response(JSON.stringify(value), {
    status,
    headers: { "Content-Type": "application/json" },
  });
}

it("previews selected pages before explicitly reserving the reviewed range", async () => {
  const requests: { url: string; body?: Record<string, unknown> }[] = [];
  vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init = {}) => {
    const url = String(input);
    const body = init.body ? (JSON.parse(String(init.body)) as Record<string, unknown>) : undefined;
    requests.push({ url, body });
    if (url.startsWith("/api/v1/packages?"))
      return json({
        items: [
          {
            package_id: "pkg",
            package_name: "Synthetic review",
            direction: "received",
            state: "complete",
            snapshot_id: snapshotID,
            page_count: 2,
          },
        ],
        limit: 250,
      });
    if (url.startsWith("/api/v1/bates/namespaces")) {
      if (init.method === "POST") throw new Error("unexpected namespace create");
      return json({ items: [namespace], total: 1 });
    }
    if (url === "/api/v1/bates/exports?limit=50") return json({ items: [], total: 0 });
    if (url === "/api/v1/bates/preview")
      return json({
        namespace,
        start_sequence: 41,
        end_sequence: 42,
        stamped_nothing: true,
        labels: [
          {
            ordinal: 1,
            occurrence_id: "a".repeat(32),
            source_page: 2,
            output_page: 1,
            label: "ACME000041",
          },
          {
            ordinal: 2,
            occurrence_id: "b".repeat(32),
            source_page: 4,
            output_page: 1,
            label: "ACME000042",
          },
        ],
      });
    if (url === "/api/v1/bates/allocations")
      return json(
        {
          allocation_id: "33333333-3333-4333-8333-333333333333",
          namespace_id: namespace.namespace_id,
          snapshot_id: snapshotID,
          recipe_sha256: await recipeDigest(body),
          state: "reserved",
          start_sequence: 41,
          end_sequence: 42,
          labels: [
            {
              ordinal: 1,
              occurrence_id: "a".repeat(32),
              source_page: 2,
              output_page: 1,
              label: "ACME000041",
            },
            {
              ordinal: 2,
              occurrence_id: "b".repeat(32),
              source_page: 4,
              output_page: 1,
              label: "ACME000042",
            },
          ],
          created_at: "2026-09-21T00:01:00Z",
        },
        201,
      );
    throw new Error(`unexpected request ${url}`);
  });

  render(BatesExportDrawer, { session: "session", onclose: vi.fn(), onauthfailure: vi.fn() });
  await fireEvent.click(await screen.findByRole("button", { name: "Preview Bates labels" }));

  const preview = await screen.findByRole("region", { name: "Tentative Bates labels" });
  expect(within(preview).getByText("ACME000041")).toBeTruthy();
  expect(within(preview).getAllByRole("row")[1]!.textContent).toContain("Source page 2");
  expect(within(preview).getByText("Not reserved")).toBeTruthy();
  expect(requests.find((request) => request.url.endsWith("/preview"))?.body).toMatchObject({
    namespace_id: namespace.namespace_id,
    snapshot_id: snapshotID,
    start_at: 0,
  });

  await fireEvent.click(screen.getByRole("button", { name: "Reserve ACME000041–ACME000042" }));
  await screen.findByText("Range reserved");
  const reservation = requests.find((request) => request.url.endsWith("/allocations"))?.body;
  expect(reservation).toMatchObject({
    snapshot_id: snapshotID,
    recipe: { namespace_id: namespace.namespace_id, start_at: 41, restamp: false },
  });
  expect(reservation?.operation_id).toMatch(/^[0-9a-f-]{36}$/);
  expect(screen.getByRole("button", { name: "Start Bates export" })).toBeTruthy();
});

it("creates and selects a namespace without reserving a range", async () => {
  const requests: { url: string; body?: Record<string, unknown> }[] = [];
  vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init = {}) => {
    const url = String(input);
    const body = init.body ? (JSON.parse(String(init.body)) as Record<string, unknown>) : undefined;
    requests.push({ url, body });
    if (url.startsWith("/api/v1/packages?"))
      return json({
        items: [
          {
            package_id: "pkg",
            package_name: "Synthetic review",
            direction: "received",
            state: "complete",
            snapshot_id: snapshotID,
            page_count: 2,
          },
        ],
        limit: 250,
      });
    if (url === "/api/v1/bates/namespaces" && init.method === "POST")
      return json(
        {
          ...namespace,
          namespace_id: "44444444-4444-4444-8444-444444444444",
          prefix: "CASE",
          padding: 8,
        },
        201,
      );
    if (url.startsWith("/api/v1/bates/namespaces")) return json({ items: [], total: 0 });
    if (url === "/api/v1/bates/exports?limit=50") return json({ items: [], total: 0 });
    throw new Error(`unexpected request ${url}`);
  });

  render(BatesExportDrawer, { session: "session", onclose: vi.fn(), onauthfailure: vi.fn() });
  await screen.findByRole("heading", { name: "New namespace" });
  await fireEvent.input(screen.getByRole("textbox", { name: "Bates prefix" }), {
    target: { value: "CASE" },
  });
  await fireEvent.click(screen.getByRole("combobox", { name: /^Bates padding/ }));
  await fireEvent.click(screen.getByRole("option", { name: "8 digits" }));
  await fireEvent.click(screen.getByRole("button", { name: "Create namespace" }));

  await waitFor(() =>
    expect(
      screen.getByRole("button", { name: "Preview Bates labels" }).hasAttribute("disabled"),
    ).toBe(false),
  );
  expect(
    requests.find((request) => request.url === "/api/v1/bates/namespaces" && request.body)?.body,
  ).toEqual({ prefix: "CASE", suffix: "", padding: 8 });
  expect(requests.some((request) => request.url.includes("/preview"))).toBe(false);
});

const allocationID = "33333333-3333-4333-8333-333333333333";
const labels = [
  {
    ordinal: 1,
    occurrence_id: "a".repeat(32),
    source_page: 2,
    output_page: 1,
    label: "ACME000041",
  },
  {
    ordinal: 2,
    occurrence_id: "b".repeat(32),
    source_page: 4,
    output_page: 1,
    label: "ACME000042",
  },
];
const earlier = {
  artifact_id: "55555555-5555-4555-8555-555555555555",
  allocation_id: "66666666-6666-4666-8666-666666666666",
  blob_sha256: "d".repeat(64),
  size: 900,
  media_type: "application/pdf",
  page_count: 1,
  recipe_sha256: "e".repeat(64),
  manifest_sha256: "f".repeat(64),
  state: "verified",
  created_at: "2026-09-20T00:00:00Z",
  pages: [
    {
      ordinal: 1,
      occurrence_id: "c".repeat(32),
      source_blob_sha256: "c".repeat(64),
      source_page: 1,
      output_page: 1,
      label: "ACME000001",
    },
  ],
};

type Route = (body: Record<string, unknown> | undefined, init: RequestInit) => Response | undefined;

function fakeServer(
  routes: Record<string, Route> = {},
): { url: string; method: string; body?: Record<string, unknown> }[] {
  const requests: { url: string; method: string; body?: Record<string, unknown> }[] = [];
  vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init = {}) => {
    const url = String(input);
    const method = init.method ?? "GET";
    const body = init.body ? (JSON.parse(String(init.body)) as Record<string, unknown>) : undefined;
    requests.push({ url, method, body });
    const routed = routes[`${method} ${url}`]?.(body, init);
    if (routed) return routed;
    if (url.startsWith("/api/v1/packages?"))
      return json({
        items: [
          {
            package_id: "pkg",
            package_name: "Synthetic review",
            direction: "received",
            state: "complete",
            snapshot_id: snapshotID,
            page_count: 2,
          },
        ],
        limit: 250,
      });
    if (url.startsWith("/api/v1/bates/namespaces")) return json({ items: [namespace], total: 1 });
    if (url === "/api/v1/bates/exports?limit=50") return json({ items: [earlier], total: 1 });
    if (url === "/api/v1/bates/preview")
      return json({
        namespace,
        start_sequence: 41,
        end_sequence: 42,
        stamped_nothing: true,
        labels,
      });
    if (url === "/api/v1/bates/allocations") {
      return json(
        {
          allocation_id: allocationID,
          namespace_id: namespace.namespace_id,
          snapshot_id: snapshotID,
          recipe_sha256: await recipeDigest(body),
          state: "reserved",
          start_sequence: 41,
          end_sequence: 42,
          labels,
          created_at: "2026-09-21T00:01:00Z",
        },
        201,
      );
    }
    if (url === "/api/v1/bates/exports" && method === "POST") {
      return json(
        {
          artifact_id: "44444444-4444-4444-8444-444444444444",
          allocation_id: allocationID,
          blob_sha256: "a".repeat(64),
          size: 1200,
          media_type: "application/pdf",
          page_count: 2,
          recipe_sha256: await recipeDigest(body),
          manifest_sha256: "b".repeat(64),
          state: "verified",
          created_at: "2026-09-21T00:02:00Z",
          pages: labels.map((label) => ({ ...label, source_blob_sha256: "c".repeat(64) })),
        },
        201,
      );
    }
    throw new Error(`unexpected request ${method} ${url}`);
  });
  return requests;
}

async function previewAndReserve(): Promise<void> {
  await fireEvent.click(await screen.findByRole("button", { name: "Preview Bates labels" }));
  await fireEvent.click(
    await screen.findByRole("button", { name: "Reserve ACME000041–ACME000042" }),
  );
}

it("opens a history export without replacing the reserved workflow", async () => {
  fakeServer();
  render(BatesExportDrawer, { session: "session", onclose: vi.fn(), onauthfailure: vi.fn() });
  await previewAndReserve();
  await screen.findByText("Range reserved");

  await fireEvent.click(
    screen.getByRole("button", { name: `Open Bates export ${earlier.allocation_id}` }),
  );

  expect(await screen.findByText("Earlier Bates export")).toBeTruthy();
  expect(screen.getByRole("button", { name: "Start Bates export" })).toBeTruthy();
  expect(screen.getByText("Reserved below. Not stamped yet.")).toBeTruthy();
  expect(screen.queryByText("Stamped PDF ready")).toBeNull();
});

it("retries a failed reservation with the same operation instead of a new preview", async () => {
  let attempts = 0;
  const requests = fakeServer({
    "POST /api/v1/bates/allocations": () =>
      ++attempts === 1 ? json({ detail: "The ledger is busy." }, 503) : undefined,
  });
  render(BatesExportDrawer, { session: "session", onclose: vi.fn(), onauthfailure: vi.fn() });
  await previewAndReserve();

  expect((await screen.findByRole("alert")).textContent).toContain("The ledger is busy.");
  expect(screen.queryByRole("button", { name: /^Reserve / })).toBeNull();
  expect(screen.queryByRole("button", { name: "Preview Bates labels" })).toBeNull();
  expect(screen.queryByRole("button", { name: "Change settings" })).toBeNull();

  await fireEvent.click(screen.getByRole("button", { name: "Retry reserve" }));
  await screen.findByText("Range reserved");

  const reservations = requests.filter((request) => request.url === "/api/v1/bates/allocations");
  expect(reservations).toHaveLength(2);
  expect(reservations[1]?.body).toEqual(reservations[0]?.body);
});

it("resumes an unfinished reservation after the drawer reopens", async () => {
  const requests = fakeServer({
    "POST /api/v1/bates/exports": () => json({ detail: "Drawer closed." }, 503),
  });
  const first = render(BatesExportDrawer, {
    session: "session",
    onclose: vi.fn(),
    onauthfailure: vi.fn(),
  });
  await previewAndReserve();
  await fireEvent.click(await screen.findByRole("button", { name: "Start Bates export" }));
  await screen.findByText("Drawer closed.");
  first.unmount();
  vi.restoreAllMocks();

  const resumed = fakeServer();
  render(BatesExportDrawer, { session: "session", onclose: vi.fn(), onauthfailure: vi.fn() });
  await fireEvent.click(await screen.findByRole("button", { name: "Resume Bates export" }));
  await screen.findByText("Stamped PDF ready");

  const original = requests.find((request) => request.url === "/api/v1/bates/allocations")?.body;
  expect(resumed.find((request) => request.url === "/api/v1/bates/allocations")?.body).toEqual(
    original,
  );
  expect(resumed.some((request) => request.url === "/api/v1/bates/preview")).toBe(false);

  cleanup();
  fakeServer();
  render(BatesExportDrawer, { session: "session", onclose: vi.fn(), onauthfailure: vi.fn() });
  await screen.findByRole("button", { name: "Preview Bates labels" });
  expect(screen.queryByRole("button", { name: "Resume Bates export" })).toBeNull();
});

it("shows why publication history failed and signs out on an expired session", async () => {
  fakeServer({
    "GET /api/v1/bates/exports?limit=50": () =>
      json({ detail: "History index is rebuilding." }, 503),
  });
  render(BatesExportDrawer, { session: "session", onclose: vi.fn(), onauthfailure: vi.fn() });
  expect(
    await screen.findByText("Publication history is unavailable: History index is rebuilding."),
  ).toBeTruthy();
  cleanup();
  vi.restoreAllMocks();

  fakeServer({
    "GET /api/v1/bates/exports?limit=50": () => json({ detail: "Session expired." }, 401),
  });
  const onauthfailure = vi.fn();
  const onclose = vi.fn();
  render(BatesExportDrawer, { session: "session", onclose, onauthfailure });
  await waitFor(() => expect(onauthfailure).toHaveBeenCalledOnce());
  expect(onclose).toHaveBeenCalledOnce();
});

it("lists imported and exported production sets across every page without requiring PDF pages", async () => {
  const fetcher = vi.spyOn(globalThis, "fetch").mockImplementation(async (input) => {
    const url = new URL(String(input), "http://docbank.test");
    if (url.pathname === "/api/v1/packages")
      return json({
        items: url.searchParams.has("after")
          ? [
              {
                package_id: "second",
                package_name: "Exported images",
                direction: "produced",
                state: "sealed",
                page_count: 0,
                member_count: 2,
              },
            ]
          : [
              {
                package_id: "first",
                package_name: "Imported load file",
                snapshot_id: "44444444-4444-4444-8444-444444444444",
                direction: "received",
                state: "partial",
                page_count: 0,
                member_count: 3,
              },
            ],
        next_after: url.searchParams.has("after") ? undefined : "first",
        limit: 250,
      });
    if (url.pathname.startsWith("/api/v1/packages/by-id/"))
      return json({ detail: "Browser sessions cannot read package members." }, 403);
    if (url.pathname.startsWith("/api/v1/bates/allocations/"))
      return json({ snapshot_id: snapshotID });
    if (url.pathname === "/api/v1/bates/exports")
      return json({
        items: url.searchParams.has("after") ? [earlier] : [],
        next_after: url.searchParams.has("after") ? undefined : "earlier",
        total: 1,
      });
    throw new Error(`Unexpected production request ${String(input)}`);
  });
  render(BatesExportDrawer, {
    mode: "productions",
    session: "session",
    onclose: vi.fn(),
    onauthfailure: vi.fn(),
  });
  expect(await screen.findByText("Imported load file")).toBeTruthy();
  expect(await screen.findByText("Exported images")).toBeTruthy();
  await waitFor(() => expect(screen.queryByText("Loading…")).toBeNull());
  const list = screen.getByRole("list", { name: "Productions" });
  expect(within(list).getAllByRole("listitem")).toHaveLength(3);
  expect(fetcher.mock.calls.map(([url]) => String(url))).not.toContainEqual(
    expect.stringContaining("/members"),
  );
  expect(within(list).getByText("Imported")).toBeTruthy();
  expect(within(list).getAllByText("Exported")).toHaveLength(2);
  expect(list.querySelectorAll("details[open]")).toHaveLength(0);
  await fireEvent.click(within(list).getByText("Bates export"));
  expect(await screen.findByRole("button", { name: "Download PDF" })).toBeTruthy();
  expect(fetcher.mock.calls.every(([, init]) => !init?.method || init.method === "GET")).toBe(true);
});

it("shows a package and its Bates export once with receipt actions inside the collapsed row", async () => {
  const receipt = {
    ...earlier,
    page_count: 2,
    pages: labels.map((label) => ({ ...label, source_blob_sha256: "c".repeat(64) })),
  };
  const requests: string[] = [];
  vi.spyOn(globalThis, "fetch").mockImplementation(async (input) => {
    const url = String(input);
    requests.push(url);
    if (url.startsWith("/api/v1/packages?"))
      return json({
        items: [
          {
            package_id: "produced-set",
            package_name: "Review production",
            snapshot_id: snapshotID,
            direction: "produced",
            state: "sealed",
            page_count: 2,
            member_count: 1,
            manifest_sha256: "1".repeat(64),
            created_at: "2026-09-21T00:00:00Z",
          },
        ],
        limit: 250,
      });
    if (url === "/api/v1/bates/exports?limit=50") return json({ items: [receipt], total: 1 });
    if (url === `/api/v1/bates/allocations/${receipt.allocation_id}`)
      return json({ snapshot_id: snapshotID });
    if (url === `/api/v1/bates/exports/${receipt.allocation_id}`) return json(receipt);
    if (url === `/api/v1/bates/exports/${receipt.allocation_id}/download`)
      return json({
        allocation_id: receipt.allocation_id,
        blob_sha256: receipt.blob_sha256,
        size: receipt.size,
        url: "/api/daemon/web-download/file?ticket=synthetic",
        name: "review.pdf",
      });
    throw new Error(`Unexpected production request ${url}`);
  });
  const click = vi.spyOn(HTMLAnchorElement.prototype, "click").mockImplementation(() => {});
  render(BatesExportDrawer, {
    mode: "productions",
    session: "session",
    onclose: vi.fn(),
    onauthfailure: vi.fn(),
  });
  await waitFor(() => {
    const name = screen.getByText("Review production");
    expect(name.closest("summary")?.textContent).toContain("ACME000041–ACME000042");
  });
  const name = screen.getByText("Review production");
  const list = screen.getByRole("list", { name: "Productions" });
  const row = within(list).getByRole("listitem");
  expect(within(list).getAllByRole("listitem")).toHaveLength(1);
  expect(row.querySelector("summary")?.textContent).toContain("ACME000041–ACME000042");
  expect(row.querySelector("summary")?.textContent).toContain("2 pages");
  expect(row.querySelector("summary")?.textContent).toContain("Exported");
  expect(row.querySelector("details")?.open).toBe(false);

  await fireEvent.click(name);
  expect(row.querySelector("details")?.open).toBe(true);
  expect(within(row).getByText("1".repeat(64))).toBeTruthy();
  expect(within(row).getByText(receipt.blob_sha256)).toBeTruthy();
  await fireEvent.click(within(row).getByRole("button", { name: "Refresh receipt" }));
  await waitFor(() => expect(requests).toContain(`/api/v1/bates/exports/${receipt.allocation_id}`));
  await waitFor(() =>
    expect(within(row).getByRole("button", { name: "Download PDF" }).hasAttribute("disabled")).toBe(
      false,
    ),
  );
  await fireEvent.click(within(row).getByRole("button", { name: "Download PDF" }));
  await waitFor(() => expect(click).toHaveBeenCalledOnce());
  expect(requests).toContain(`/api/v1/bates/exports/${receipt.allocation_id}/download`);
  await fireEvent.click(name);
  expect(row.querySelector("details")?.open).toBe(false);
});

it("shows Productions while an allocation is pending and loads other allocations independently", async () => {
  let finishAllocation!: (response: Response) => void;
  const nextAllocationID = "77777777-7777-4777-8777-777777777777";
  const fetcher = vi.spyOn(globalThis, "fetch").mockImplementation(async (input) => {
    const url = String(input);
    if (url.startsWith("/api/v1/packages?"))
      return json({
        items: [
          {
            package_id: "produced-set",
            package_name: "Review production",
            snapshot_id: snapshotID,
            direction: "produced",
            state: "sealed",
            page_count: 2,
          },
        ],
        limit: 250,
      });
    if (url === "/api/v1/bates/exports?limit=50")
      return json({ items: [earlier, { ...earlier, allocation_id: nextAllocationID }], total: 2 });
    if (url === `/api/v1/bates/allocations/${earlier.allocation_id}`)
      return new Promise<Response>((resolve) => {
        finishAllocation = resolve;
      });
    if (url === `/api/v1/bates/allocations/${nextAllocationID}`)
      return json({ snapshot_id: "88888888-8888-4888-8888-888888888888" });
    throw new Error(`Unexpected request ${url}`);
  });
  render(BatesExportDrawer, {
    mode: "productions",
    session: "session",
    onclose: vi.fn(),
    onauthfailure: vi.fn(),
  });
  await waitFor(() => expect(finishAllocation).toBeTypeOf("function"));
  const list = await screen.findByRole("list", { name: "Productions" });
  expect(within(list).getByText("Review production")).toBeTruthy();
  expect(within(list).getAllByRole("listitem")).toHaveLength(3);
  await waitFor(() =>
    expect(fetcher.mock.calls.map(([url]) => String(url))).toContain(
      `/api/v1/bates/allocations/${nextAllocationID}`,
    ),
  );
  finishAllocation(json({ snapshot_id: snapshotID }));
  await waitFor(() => expect(within(list).getAllByRole("listitem")).toHaveLength(2));
  expect(within(list).getByText("Review production").closest("summary")?.textContent).toContain(
    "ACME000001–ACME000001",
  );
});

it.each(["packages", "allocation"])("keeps loaded exports when %s fails", async (failure) => {
  vi.spyOn(globalThis, "fetch").mockImplementation(async (input) => {
    const url = String(input);
    if (url.startsWith("/api/v1/packages?"))
      return failure === "packages"
        ? json({ detail: "Package index unavailable." }, 503)
        : json({ items: [], limit: 250 });
    if (url === "/api/v1/bates/exports?limit=50") return json({ items: [earlier], total: 1 });
    if (url.startsWith("/api/v1/bates/allocations/"))
      return failure === "allocation"
        ? json({ detail: "Allocation unavailable." }, 503)
        : json({ snapshot_id: snapshotID });
    throw new Error(`Unexpected request ${url}`);
  });
  render(BatesExportDrawer, {
    mode: "productions",
    session: "session",
    onclose: vi.fn(),
    onauthfailure: vi.fn(),
  });
  expect(await screen.findByText("Bates export")).toBeTruthy();
  expect(
    await screen.findByText(
      failure === "packages" ? "Package index unavailable." : /Allocation unavailable/,
    ),
  ).toBeTruthy();
});

it("builds a verified recipient ZIP from saved review files in Productions and refuses mismatches or stamped exports", async () => {
  const prep = JSON.parse(
    readFileSync("../cmd/docbank/testdata/redaction-preparation.json", "utf8"),
  ) as RedactionPreparation;
  const masks: RedactionMask[] = [
    {
      id: "33333333-3333-4333-8333-333333333333",
      selector: { kind: "page", map_sha256: prep.map.sha256, pages: [1] },
    },
  ];
  const selection = { node_id: prep.selection.node_id, source: prep.selection.source };
  const preparationSHA = pageDigest({ ...prep, selection });
  const decisionsSHA = pageDigest(
    masks.map((m) => ({
      id: m.id,
      member_id: selection.source.version_id,
      action: "redact",
      reason: "",
      label: "",
      uncertain: false,
      selector: m.selector,
    })),
  );
  const rendererRecipe = {
    contract: "raster-redaction/v1",
    dpi: 300,
    font_sha256: "1".repeat(64),
    max_axis: 4000,
    max_pixels: 12_000_000,
    max_staging_bytes: 512 << 20,
    padding_pixels: 2,
    page_timeout_seconds: 60,
    qualified_peak_rss_bytes: 1 << 30,
    renderer_sha256: "2".repeat(64),
    wasm_memory_bytes: 512 << 20,
    writer_version: "v3",
  };
  const resolvedBase = {
    contract: "redaction-plan/v1",
    map_sha256: prep.map.sha256,
    recipe_sha256: pageDigest(rendererRecipe),
    page_count: 1,
    pages: prep.map.pages,
    gaps: prep.map.gaps,
    redact_boxes: [],
    removed: [],
    runs: [{ page: 1, text: "[REDACTED]" }],
    uncertain_decision_ids: [],
    regions: [],
  };
  const resolved = { ...resolvedBase, sha256: pageDigest(resolvedBase) };
  const reviewIdentity = {
    contract: "native-pdf-redaction-review/v1",
    selection,
    preparation_sha256: preparationSHA,
    decisions_sha256: decisionsSHA,
    recipe: rendererRecipe,
    resolved,
  };
  const review = {
    ...reviewIdentity,
    observed_node_revision: prep.selection.revision,
    sha256: pageDigest(reviewIdentity),
  };

  const numberedAlloc = "99999999-9999-4999-8999-999999999999";
  const numberedArtifact = {
    artifact_id: "88888888-8888-4888-8888-888888888888",
    allocation_id: numberedAlloc,
    state: "verified",
    media_type: "application/pdf",
    size: 512,
    page_count: 1,
    blob_sha256: "d".repeat(64),
    recipe_sha256: "c".repeat(64),
    manifest_sha256: "b".repeat(64),
    created_at: "2026-09-21T00:02:00Z",
    pages: [
      {
        ordinal: 1,
        occurrence_id: "occ-1",
        source_blob_sha256: "a".repeat(64),
        source_page: 1,
        output_page: 1,
        label: "ACME000010",
      },
    ],
    allocation: {
      allocation_id: numberedAlloc,
      namespace_id: namespace.namespace_id,
      snapshot_id: snapshotID,
      recipe_sha256: "c".repeat(64),
      state: "committed",
      start_sequence: 10,
      end_sequence: 10,
      labels: [
        {
          ordinal: 1,
          occurrence_id: "occ-1",
          source_page: 1,
          output_page: 1,
          label: "ACME000010",
        },
      ],
      created_at: "2026-09-21T00:02:00Z",
    },
    namespace,
    recipe: {
      contract: "native-pdf-numbered/v1",
      preparation_sha256: preparationSHA,
      decisions_sha256: decisionsSHA,
      review_sha256: review.sha256,
      resolved_sha256: resolved.sha256,
      page_count: 1,
    },
  };
  const stampedAlloc = "77777777-7777-4777-8777-777777777777";
  const stampedArtifact = {
    ...numberedArtifact,
    artifact_id: "66666666-6666-4666-8666-666666666666",
    allocation_id: stampedAlloc,
    pages: [{ ...numberedArtifact.pages[0]!, label: "ACME000020" }],
    allocation: {
      ...numberedArtifact.allocation,
      allocation_id: stampedAlloc,
      start_sequence: 20,
      end_sequence: 20,
      labels: [{ ...numberedArtifact.allocation.labels[0]!, label: "ACME000020" }],
    },
    recipe: { contract: "bates-stamp/v1" },
  };
  const textSHA = "85cc447c25875d0040f98bccb40aa49586270f026d482a20e5f0367fa58132c9";
  const profile = { encoding: "utf-8", date_format: "", declared_timezone: "" };
  const fileEntry = (path: string) => ({ path, size: 10, sha256: "f".repeat(64) });
  const packageBuilds: Record<string, unknown>[] = [];
  const downloads: { href: string; download: string }[] = [];
  vi.spyOn(HTMLAnchorElement.prototype, "click").mockImplementation(function (
    this: HTMLAnchorElement,
  ) {
    downloads.push({ href: this.href, download: this.download });
  });

  vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init = {}) => {
    const url = String(input);
    if (url.startsWith("/api/v1/packages?")) return json({ items: [], limit: 250 });
    if (url === "/api/v1/bates/exports?limit=50")
      return json({
        items: [
          { ...numberedArtifact, recipe: undefined, allocation: undefined, namespace: undefined },
          { ...stampedArtifact, recipe: undefined, allocation: undefined, namespace: undefined },
        ],
        total: 2,
      });
    if (url.startsWith("/api/v1/bates/allocations/")) return json({ snapshot_id: snapshotID });
    if (url.startsWith("/api/v1/bates/exports/candidates?")) {
      const label = new URL(url, "https://docbank.invalid").searchParams.get("bates_label");
      const target = label === "ACME000010" ? numberedArtifact : stampedArtifact;
      return json({
        items: [
          {
            artifact_id: target.artifact_id,
            allocation_id: target.allocation_id,
            snapshot_id: snapshotID,
            blob_sha256: target.blob_sha256,
            manifest_sha256: target.manifest_sha256,
            state: "verified",
            media_type: "application/pdf",
            size: target.size,
            page_count: target.page_count,
            created_at: target.created_at,
            evidence_truncated: false,
            evidence: [{ kind: "label", label, output_page: 1, occurrence_id: "occ-1" }],
          },
        ],
      });
    }
    if (url === `/api/v1/bates/exports/${numberedAlloc}`) return json(numberedArtifact);
    if (url === `/api/v1/bates/exports/${stampedAlloc}`) return json(stampedArtifact);
    if (url === "/api/v1/redaction/recipient-packages" && init.method === "POST") {
      packageBuilds.push(JSON.parse(String(init.body)) as Record<string, unknown>);
      return json(
        {
          contract: "native-pdf-recipient-download/v1",
          id: "e".repeat(48),
          expires_at: "2026-01-01T00:02:00Z",
          name: "recipient.zip",
          verification: "masks_text_and_numbers",
          url: "/api/daemon/web-download/file?ticket=" + "A".repeat(43),
          size: 1234,
          sha256: "e".repeat(64),
          receipt: {
            contract: "native-pdf-recipient-package/v1",
            document_count: 1,
            page_count: 1,
            dat_profile: {
              ...profile,
              id: "dat-concordance-v1",
              field: 20,
              qualifier: 254,
              newline_in_field: 174,
              header_row: true,
              columns: ["DOCID", "LABELSET", "BEGBATES", "ENDBATES", "PDF", "TEXT", "PAGECOUNT"],
            },
            opt_profile: {
              ...profile,
              id: "opt-standard-v1",
              field: 44,
              qualifier: 0,
              newline_in_field: 0,
              header_row: false,
              columns: [
                "ImageKey",
                "VolumeName",
                "ImagePath",
                "DocumentBreak",
                "FolderBreak",
                "BoxBreak",
                "PageCount",
              ],
            },
            load_file: fileEntry("VOL001/DATA.DAT"),
            page_map: fileEntry("VOL001/DATA.OPT"),
            mapping: fileEntry("mapping.json"),
            documents: [
              {
                ordinal: 1,
                document_id: "ACME000010",
                allocation_id: numberedAlloc,
                namespace_id: namespace.namespace_id,
                artifact_manifest_sha256: "b".repeat(64),
                recipe_sha256: "c".repeat(64),
                review_sha256: review.sha256,
                page_count: 1,
                labels: ["ACME000010"],
                pdf: { path: "VOL001/PDF/000001.pdf", size: 512, sha256: "d".repeat(64) },
                text: { path: "VOL001/TEXT/000001.txt", size: 11, sha256: textSHA },
              },
            ],
          },
        },
        201,
      );
    }
    if (url === "/api/v1/redaction/recipient-packages" && init.method === "DELETE")
      return new Response(null, { status: 204 });
    throw new Error(`Unexpected request ${url}`);
  });

  render(BatesExportDrawer, {
    mode: "productions",
    session: "session",
    onclose: vi.fn(),
    onauthfailure: vi.fn(),
  });

  // Search for a stamped export: Recipient ZIP must not appear.
  const batesInput = await screen.findByRole("textbox", { name: "Bates number" });
  await fireEvent.input(batesInput, { target: { value: "ACME000020" } });
  await fireEvent.click(screen.getByRole("button", { name: "Find" }));
  await screen.findByText("Stamped export");
  expect(screen.queryByText("Recipient ZIP")).toBeNull();

  // Search for a numbered redaction: Recipient ZIP appears.
  await fireEvent.input(batesInput, { target: { value: "ACME000010" } });
  await fireEvent.click(screen.getByRole("button", { name: "Find" }));
  await screen.findByText("Numbered redaction");
  await fireEvent.click(screen.getByText("Recipient ZIP"));

  const downloadBtn = screen.getByRole("button", {
    name: "Download recipient ZIP",
  }) as HTMLButtonElement;
  expect(downloadBtn.disabled).toBe(true);

  const jsonFile = (value: unknown, name: string) =>
    new File([JSON.stringify(value)], name, { type: "application/json" });

  // Mismatched masks file fails locally without calling the server.
  await fireEvent.change(screen.getByLabelText("Choose preparation"), {
    target: { files: [jsonFile(prep, "prep.json")] },
  });
  await fireEvent.change(screen.getByLabelText("Choose masks"), {
    target: {
      files: [
        jsonFile(
          [
            {
              id: "44444444-4444-4444-8444-444444444444",
              selector: { kind: "page", map_sha256: prep.map.sha256, pages: [1] },
            },
          ],
          "wrong-masks.json",
        ),
      ],
    },
  });
  await fireEvent.change(screen.getByLabelText("Choose review"), {
    target: { files: [jsonFile(review, "review.json")] },
  });
  expect(downloadBtn.disabled).toBe(false);
  await fireEvent.click(downloadBtn);
  expect((await screen.findByRole("alert")).textContent).toContain("does not match");
  expect(packageBuilds).toHaveLength(0);

  // Valid triplet posts the exact review and downloads recipient.zip.
  await fireEvent.change(screen.getByLabelText("Choose masks"), {
    target: { files: [jsonFile(masks, "masks.json")] },
  });
  await fireEvent.click(downloadBtn);
  await waitFor(() => expect(downloads).toHaveLength(1));
  expect(downloads[0]!.download).toBe("recipient.zip");
  expect(packageBuilds).toHaveLength(1);
  expect(packageBuilds[0]).toMatchObject({
    documents: [
      {
        allocation_id: numberedAlloc,
        review_sha256: review.sha256,
      },
    ],
  });
  expect(
    await screen.findByText("Download started. Keep Productions open until it finishes."),
  ).toBeTruthy();

  // Productions list lazy-loads details on expand and shows Recipient ZIP only for numbered redactions.
  await fireEvent.click(screen.getByRole("button", { name: "Clear" }));
  const list = await screen.findByRole("list", { name: "Productions" });
  const rows = within(list).getAllByRole("listitem");
  await fireEvent.click(within(rows[0]!).getByText("ACME000010–ACME000010"));
  await within(rows[0]!).findByText("Recipient ZIP");
  await fireEvent.click(within(rows[1]!).getByText("ACME000020–ACME000020"));
  await waitFor(() =>
    expect(within(rows[1]!).getByRole("button", { name: "Download PDF" })).toBeTruthy(),
  );
  expect(within(rows[1]!).queryByText("Recipient ZIP")).toBeNull();
});

it("preserves hydrated Recipient ZIP controls and selected files while later history pages load, and recovers drawer-level cleanup failure after clearing search", async () => {
  const prep = JSON.parse(
    readFileSync("../cmd/docbank/testdata/redaction-preparation.json", "utf8"),
  ) as RedactionPreparation;
  const masks: RedactionMask[] = [
    {
      id: "33333333-3333-4333-8333-333333333333",
      selector: { kind: "page", map_sha256: prep.map.sha256, pages: [1] },
    },
  ];
  const selection = { node_id: prep.selection.node_id, source: prep.selection.source };
  const preparationSHA = pageDigest({ ...prep, selection });
  const decisionsSHA = pageDigest(
    masks.map((m) => ({
      id: m.id,
      member_id: selection.source.version_id,
      action: "redact",
      reason: "",
      label: "",
      uncertain: false,
      selector: m.selector,
    })),
  );
  const rendererRecipe = {
    contract: "raster-redaction/v1",
    dpi: 300,
    font_sha256: "1".repeat(64),
    max_axis: 4000,
    max_pixels: 12_000_000,
    max_staging_bytes: 512 << 20,
    padding_pixels: 2,
    page_timeout_seconds: 60,
    qualified_peak_rss_bytes: 1 << 30,
    renderer_sha256: "2".repeat(64),
    wasm_memory_bytes: 512 << 20,
    writer_version: "v3",
  };
  const resolvedBase = {
    contract: "redaction-plan/v1",
    map_sha256: prep.map.sha256,
    recipe_sha256: pageDigest(rendererRecipe),
    page_count: 1,
    pages: prep.map.pages,
    gaps: prep.map.gaps,
    redact_boxes: [],
    removed: [],
    runs: [{ page: 1, text: "[REDACTED]" }],
    uncertain_decision_ids: [],
    regions: [],
  };
  const resolved = { ...resolvedBase, sha256: pageDigest(resolvedBase) };
  const reviewIdentity = {
    contract: "native-pdf-redaction-review/v1",
    selection,
    preparation_sha256: preparationSHA,
    decisions_sha256: decisionsSHA,
    recipe: rendererRecipe,
    resolved,
  };
  const review = {
    ...reviewIdentity,
    observed_node_revision: prep.selection.revision,
    sha256: pageDigest(reviewIdentity),
  };

  const firstAlloc = "99999999-9999-4999-8999-999999999999";
  const secondAlloc = "55555555-5555-4555-8555-555555555555";
  const firstArtifact = {
    artifact_id: "88888888-8888-4888-8888-888888888888",
    allocation_id: firstAlloc,
    state: "verified",
    media_type: "application/pdf",
    size: 512,
    page_count: 1,
    blob_sha256: "d".repeat(64),
    recipe_sha256: "c".repeat(64),
    manifest_sha256: "b".repeat(64),
    created_at: "2026-09-21T00:02:00Z",
    pages: [
      {
        ordinal: 1,
        occurrence_id: "occ-1",
        source_blob_sha256: "a".repeat(64),
        source_page: 1,
        output_page: 1,
        label: "ACME000010",
      },
    ],
    allocation: {
      allocation_id: firstAlloc,
      namespace_id: namespace.namespace_id,
      snapshot_id: snapshotID,
      recipe_sha256: "c".repeat(64),
      state: "committed",
      start_sequence: 10,
      end_sequence: 10,
      labels: [
        {
          ordinal: 1,
          occurrence_id: "occ-1",
          source_page: 1,
          output_page: 1,
          label: "ACME000010",
        },
      ],
      created_at: "2026-09-21T00:02:00Z",
    },
    namespace,
    recipe: {
      contract: "native-pdf-numbered/v1",
      preparation_sha256: preparationSHA,
      decisions_sha256: decisionsSHA,
      review_sha256: review.sha256,
      resolved_sha256: resolved.sha256,
      page_count: 1,
    },
  };
  const secondSummary = {
    ...firstArtifact,
    artifact_id: "44444444-4444-4444-8444-444444444444",
    allocation_id: secondAlloc,
    pages: [{ ...firstArtifact.pages[0]!, label: "ACME000030" }],
    recipe: undefined,
    allocation: undefined,
    namespace: undefined,
  };

  let finishSecondPage!: (res: Response) => void;
  let finishDelete!: (res: Response) => void;
  let deletes = 0;

  vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init = {}) => {
    const url = String(input);
    if (url.startsWith("/api/v1/packages?")) return json({ items: [], limit: 250 });
    if (url === "/api/v1/bates/exports?limit=50")
      return json({
        items: [
          { ...firstArtifact, recipe: undefined, allocation: undefined, namespace: undefined },
        ],
        next_after: firstArtifact.artifact_id,
        total: 2,
      });
    if (url === `/api/v1/bates/exports?limit=50&after=${firstArtifact.artifact_id}`)
      return new Promise<Response>((resolve) => {
        finishSecondPage = resolve;
      });
    if (url.startsWith("/api/v1/bates/allocations/")) return json({ snapshot_id: snapshotID });
    if (url === `/api/v1/bates/exports/${firstAlloc}`) return json(firstArtifact);
    if (url.startsWith("/api/v1/bates/exports/candidates?"))
      return json({
        items: [
          {
            artifact_id: firstArtifact.artifact_id,
            allocation_id: firstArtifact.allocation_id,
            snapshot_id: snapshotID,
            blob_sha256: firstArtifact.blob_sha256,
            manifest_sha256: firstArtifact.manifest_sha256,
            state: "verified",
            media_type: "application/pdf",
            size: firstArtifact.size,
            page_count: firstArtifact.page_count,
            created_at: firstArtifact.created_at,
            evidence_truncated: false,
            evidence: [
              { kind: "label", label: "ACME000010", output_page: 1, occurrence_id: "occ-1" },
            ],
          },
        ],
      });
    if (url === "/api/v1/redaction/recipient-packages" && init.method === "POST")
      return new Promise<Response>((_resolve, reject) => {
        const signal = init.signal as AbortSignal | undefined;
        signal?.addEventListener("abort", () => reject(signal.reason), { once: true });
      });
    if (url === "/api/v1/redaction/recipient-packages" && init.method === "DELETE") {
      deletes++;
      if (deletes === 1)
        return new Promise<Response>((resolve) => {
          finishDelete = resolve;
        });
      return new Response(null, { status: 204 });
    }
    throw new Error(`Unexpected request ${url}`);
  });

  render(BatesExportDrawer, {
    mode: "productions",
    session: "session",
    onclose: vi.fn(),
    onauthfailure: vi.fn(),
  });

  await waitFor(() => expect(finishSecondPage).toBeTypeOf("function"));
  const list = await screen.findByRole("list", { name: "Productions" });
  const firstRow = within(list).getAllByRole("listitem")[0]!;
  await fireEvent.click(within(firstRow).getByText("ACME000010–ACME000010"));
  await within(firstRow).findByText("Recipient ZIP");
  await fireEvent.click(within(firstRow).getByText("Recipient ZIP"));
  const jsonFile = (value: unknown, name: string) =>
    new File([JSON.stringify(value)], name, { type: "application/json" });
  await fireEvent.change(within(firstRow).getByLabelText("Choose preparation"), {
    target: { files: [jsonFile(prep, "saved-prep.json")] },
  });
  expect(within(firstRow).getByText("saved-prep.json")).toBeTruthy();

  // Resolving the next history page must preserve hydrated details and selected files.
  finishSecondPage(json({ items: [secondSummary], total: 2 }));
  await within(list).findByText("ACME000030–ACME000030");
  expect(within(firstRow).getByText("Recipient ZIP")).toBeTruthy();
  expect(within(firstRow).getByText("saved-prep.json")).toBeTruthy();

  // Canceling a build in search and clearing before DELETE finishes must expose drawer recovery on failure.
  const batesInput = screen.getByRole("textbox", { name: "Bates number" });
  await fireEvent.input(batesInput, { target: { value: "ACME000010" } });
  await fireEvent.click(screen.getByRole("button", { name: "Find" }));
  const matches = await screen.findByRole("list", { name: "Matching productions" });
  await fireEvent.click(await within(matches).findByText("Recipient ZIP"));
  await fireEvent.change(within(matches).getByLabelText("Choose preparation"), {
    target: { files: [jsonFile(prep, "prep.json")] },
  });
  await fireEvent.change(within(matches).getByLabelText("Choose masks"), {
    target: { files: [jsonFile(masks, "masks.json")] },
  });
  await fireEvent.change(within(matches).getByLabelText("Choose review"), {
    target: { files: [jsonFile(review, "review.json")] },
  });
  await fireEvent.click(within(matches).getByRole("button", { name: "Download recipient ZIP" }));
  const cancelBtn = await within(matches).findByRole("button", { name: "Cancel recipient ZIP" });
  await fireEvent.click(cancelBtn);
  await waitFor(() => expect(finishDelete).toBeTypeOf("function"));
  await fireEvent.click(screen.getByRole("button", { name: "Clear" }));
  expect(deletes).toBe(1);

  finishDelete(json({ detail: "Busy disk" }, 500));
  const releaseBtn = await screen.findByRole("button", { name: "Release recipient ZIP" });
  await fireEvent.click(releaseBtn);
  await waitFor(() => expect(deletes).toBe(2));
  await waitFor(() =>
    expect(screen.queryByRole("button", { name: "Release recipient ZIP" })).toBeNull(),
  );
});

it("combines multiple completed numbered redactions in order from Productions with fail-closed local checks", async () => {
  const prep = JSON.parse(
    readFileSync("../cmd/docbank/testdata/redaction-preparation.json", "utf8"),
  ) as RedactionPreparation;
  const makeReview = (maskID: string, textOut: string) => {
    const masks: RedactionMask[] = [
      {
        id: maskID,
        selector: { kind: "page", map_sha256: prep.map.sha256, pages: [1] },
      },
    ];
    const selection = { node_id: prep.selection.node_id, source: prep.selection.source };
    const preparationSHA = pageDigest({ ...prep, selection });
    const decisionsSHA = pageDigest(
      masks.map((m) => ({
        id: m.id,
        member_id: selection.source.version_id,
        action: "redact",
        reason: "",
        label: "",
        uncertain: false,
        selector: m.selector,
      })),
    );
    const rendererRecipe = {
      contract: "raster-redaction/v1",
      dpi: 300,
      font_sha256: "1".repeat(64),
      max_axis: 4000,
      max_pixels: 12_000_000,
      max_staging_bytes: 512 << 20,
      padding_pixels: 2,
      page_timeout_seconds: 60,
      qualified_peak_rss_bytes: 1 << 30,
      renderer_sha256: "2".repeat(64),
      wasm_memory_bytes: 512 << 20,
      writer_version: "v3",
    };
    const resolvedBase = {
      contract: "redaction-plan/v1",
      map_sha256: prep.map.sha256,
      recipe_sha256: pageDigest(rendererRecipe),
      page_count: 1,
      pages: prep.map.pages,
      gaps: prep.map.gaps,
      redact_boxes: [],
      removed: [],
      runs: [{ page: 1, text: textOut }],
      uncertain_decision_ids: [],
      regions: [],
    };
    const resolved = { ...resolvedBase, sha256: pageDigest(resolvedBase) };
    const reviewIdentity = {
      contract: "native-pdf-redaction-review/v1",
      selection,
      preparation_sha256: preparationSHA,
      decisions_sha256: decisionsSHA,
      recipe: rendererRecipe,
      resolved,
    };
    const review = {
      ...reviewIdentity,
      observed_node_revision: prep.selection.revision,
      sha256: pageDigest(reviewIdentity),
    };
    return { masks, preparationSHA, decisionsSHA, resolved, review };
  };

  const first = makeReview("33333333-3333-4333-8333-333333333333", "[REDACTED]");
  const second = makeReview("44444444-4444-4444-8444-444444444444", "SAFE TEXT");
  const firstAlloc = "99999999-9999-4999-8999-999999999999";
  const secondAlloc = "55555555-5555-4555-8555-555555555555";
  const stampedAlloc = "77777777-7777-4777-8777-777777777777";
  const makeArtifact = (
    artifactID: string,
    allocationID: string,
    label: string,
    seq: number,
    blobHash: string,
    data: ReturnType<typeof makeReview>,
  ) => ({
    artifact_id: artifactID,
    allocation_id: allocationID,
    state: "verified",
    media_type: "application/pdf",
    size: 512,
    page_count: 1,
    blob_sha256: blobHash,
    recipe_sha256: "c".repeat(64),
    manifest_sha256: "b".repeat(64),
    created_at: "2026-09-21T00:02:00Z",
    pages: [
      {
        ordinal: 1,
        occurrence_id: `occ-${seq}`,
        source_blob_sha256: "a".repeat(64),
        source_page: 1,
        output_page: 1,
        label,
      },
    ],
    allocation: {
      allocation_id: allocationID,
      namespace_id: namespace.namespace_id,
      snapshot_id: snapshotID,
      recipe_sha256: "c".repeat(64),
      state: "committed",
      start_sequence: seq,
      end_sequence: seq,
      labels: [
        {
          ordinal: 1,
          occurrence_id: `occ-${seq}`,
          source_page: 1,
          output_page: 1,
          label,
        },
      ],
      created_at: "2026-09-21T00:02:00Z",
    },
    namespace,
    recipe: {
      contract: "native-pdf-numbered/v1",
      preparation_sha256: data.preparationSHA,
      decisions_sha256: data.decisionsSHA,
      review_sha256: data.review.sha256,
      resolved_sha256: data.resolved.sha256,
      page_count: 1,
    },
  });

  const firstArtifact = makeArtifact(
    "88888888-8888-4888-8888-888888888888",
    firstAlloc,
    "ACME000010",
    10,
    "d".repeat(64),
    first,
  );
  const secondArtifact = makeArtifact(
    "66666666-6666-4666-8666-666666666666",
    secondAlloc,
    "ACME000020",
    20,
    "e".repeat(64),
    second,
  );
  const stampedArtifact = {
    ...firstArtifact,
    artifact_id: "12121212-1212-4121-8121-121212121212",
    allocation_id: stampedAlloc,
    pages: [{ ...firstArtifact.pages[0]!, label: "ACME000030" }],
    recipe: { contract: "bates-stamp/v1" },
  };

  const firstTextSHA = "85cc447c25875d0040f98bccb40aa49586270f026d482a20e5f0367fa58132c9";
  const secondTextSHA = "79eadef7764b2f96800d66e9e57dbf9d94cd76565c732035d53deb3dd8009b25";
  const profile = { encoding: "utf-8", date_format: "", declared_timezone: "" };
  const fileEntry = (path: string) => ({ path, size: 10, sha256: "f".repeat(64) });
  const packageBuilds: Record<string, unknown>[] = [];
  const downloads: { href: string; download: string }[] = [];
  vi.spyOn(HTMLAnchorElement.prototype, "click").mockImplementation(function (
    this: HTMLAnchorElement,
  ) {
    downloads.push({ href: this.href, download: this.download });
  });

  vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init = {}) => {
    const url = String(input);
    if (url.startsWith("/api/v1/packages?")) return json({ items: [], limit: 250 });
    if (url === "/api/v1/bates/exports?limit=50")
      return json({
        items: [firstArtifact, secondArtifact, stampedArtifact].map((item) => ({
          ...item,
          recipe: undefined,
          allocation: undefined,
          namespace: undefined,
        })),
        total: 3,
      });
    if (url.startsWith("/api/v1/bates/allocations/")) return json({ snapshot_id: snapshotID });
    if (url === `/api/v1/bates/exports/${firstAlloc}`) return json(firstArtifact);
    if (url === `/api/v1/bates/exports/${secondAlloc}`) return json(secondArtifact);
    if (url === `/api/v1/bates/exports/${stampedAlloc}`) return json(stampedArtifact);
    if (url === "/api/v1/redaction/recipient-packages" && init.method === "POST") {
      packageBuilds.push(JSON.parse(String(init.body)) as Record<string, unknown>);
      return json(
        {
          contract: "native-pdf-recipient-download/v1",
          id: "e".repeat(48),
          expires_at: "2026-01-01T00:02:00Z",
          name: "recipient.zip",
          verification: "masks_text_and_numbers",
          url: "/api/daemon/web-download/file?ticket=" + "B".repeat(43),
          size: 2048,
          sha256: "e".repeat(64),
          receipt: {
            contract: "native-pdf-recipient-package/v1",
            document_count: 2,
            page_count: 2,
            dat_profile: {
              ...profile,
              id: "dat-concordance-v1",
              field: 20,
              qualifier: 254,
              newline_in_field: 174,
              header_row: true,
              columns: ["DOCID", "LABELSET", "BEGBATES", "ENDBATES", "PDF", "TEXT", "PAGECOUNT"],
            },
            opt_profile: {
              ...profile,
              id: "opt-standard-v1",
              field: 44,
              qualifier: 0,
              newline_in_field: 0,
              header_row: false,
              columns: [
                "ImageKey",
                "VolumeName",
                "ImagePath",
                "DocumentBreak",
                "FolderBreak",
                "BoxBreak",
                "PageCount",
              ],
            },
            load_file: fileEntry("VOL001/DATA.DAT"),
            page_map: fileEntry("VOL001/DATA.OPT"),
            mapping: fileEntry("mapping.json"),
            documents: [
              {
                ordinal: 1,
                document_id: "ACME000020",
                allocation_id: secondAlloc,
                namespace_id: namespace.namespace_id,
                artifact_manifest_sha256: "b".repeat(64),
                recipe_sha256: "c".repeat(64),
                review_sha256: second.review.sha256,
                page_count: 1,
                labels: ["ACME000020"],
                pdf: { path: "VOL001/PDF/000001.pdf", size: 512, sha256: "e".repeat(64) },
                text: { path: "VOL001/TEXT/000001.txt", size: 10, sha256: secondTextSHA },
              },
              {
                ordinal: 2,
                document_id: "ACME000010",
                allocation_id: firstAlloc,
                namespace_id: namespace.namespace_id,
                artifact_manifest_sha256: "b".repeat(64),
                recipe_sha256: "c".repeat(64),
                review_sha256: first.review.sha256,
                page_count: 1,
                labels: ["ACME000010"],
                pdf: { path: "VOL001/PDF/000002.pdf", size: 512, sha256: "d".repeat(64) },
                text: { path: "VOL001/TEXT/000002.txt", size: 11, sha256: firstTextSHA },
              },
            ],
          },
        },
        201,
      );
    }
    if (url === "/api/v1/redaction/recipient-packages" && init.method === "DELETE")
      return new Response(null, { status: 204 });
    throw new Error(`Unexpected request ${url}`);
  });

  render(BatesExportDrawer, {
    mode: "productions",
    session: "session",
    onclose: vi.fn(),
    onauthfailure: vi.fn(),
  });

  await fireEvent.click(await screen.findByRole("button", { name: "Combine recipient ZIP" }));
  const picker = await screen.findByRole("list", { name: "Numbered redactions" });
  expect(within(picker).getByText(/ACME000010–ACME000010/)).toBeTruthy();
  expect(within(picker).getByText(/ACME000020–ACME000020/)).toBeTruthy();
  expect(within(picker).queryByText(/ACME000030/)).toBeNull();

  await fireEvent.click(within(picker).getByRole("checkbox", { name: /ACME000010–ACME000010/ }));
  await fireEvent.click(within(picker).getByRole("checkbox", { name: /ACME000020–ACME000020/ }));

  const batchSection = screen.getByRole("region", { name: "Combine recipient ZIP" });
  const selectedList = within(batchSection).getByRole("list", { name: "Selected documents" });
  const jsonFile = (value: unknown, name: string) =>
    new File([JSON.stringify(value)], name, { type: "application/json" });

  // Attach files for first doc, then reorder second doc ahead of first; files must follow their row.
  const firstCard = within(selectedList).getByRole("listitem", { name: "ACME000010–ACME000010" });
  await fireEvent.change(within(firstCard).getByLabelText("Choose preparation"), {
    target: { files: [jsonFile(prep, "first-prep.json")] },
  });
  await fireEvent.change(within(firstCard).getByLabelText("Choose masks"), {
    target: { files: [jsonFile(first.masks, "first-masks.json")] },
  });
  await fireEvent.change(within(firstCard).getByLabelText("Choose review"), {
    target: { files: [jsonFile(first.review, "first-review.json")] },
  });

  await fireEvent.click(
    within(selectedList).getByRole("button", { name: "Move ACME000020–ACME000020 up" }),
  );
  const reordered = within(selectedList).getAllByRole("listitem");
  expect(reordered[0]!.getAttribute("aria-label")).toBe("ACME000020–ACME000020");
  expect(reordered[1]!.getAttribute("aria-label")).toBe("ACME000010–ACME000010");
  expect(within(reordered[1]!).getByText("first-prep.json")).toBeTruthy();

  // Mismatched review files for ACME000020 fail locally naming that delivery before any POST.
  const secondCard = reordered[0]!;
  await fireEvent.change(within(secondCard).getByLabelText("Choose preparation"), {
    target: { files: [jsonFile(prep, "second-prep.json")] },
  });
  await fireEvent.change(within(secondCard).getByLabelText("Choose masks"), {
    target: { files: [jsonFile(first.masks, "wrong-masks.json")] },
  });
  await fireEvent.change(within(secondCard).getByLabelText("Choose review"), {
    target: { files: [jsonFile(first.review, "wrong-review.json")] },
  });
  const submitBtn = within(batchSection).getByRole("button", {
    name: "Download combined recipient ZIP",
  });
  await fireEvent.click(submitBtn);
  expect((await within(batchSection).findByRole("alert")).textContent).toContain(
    "ACME000020–ACME000020",
  );
  expect(packageBuilds).toHaveLength(0);

  // Supply matching files for ACME000020 and build in the explicit reordered sequence.
  await fireEvent.change(within(secondCard).getByLabelText("Choose masks"), {
    target: { files: [jsonFile(second.masks, "second-masks.json")] },
  });
  await fireEvent.change(within(secondCard).getByLabelText("Choose review"), {
    target: { files: [jsonFile(second.review, "second-review.json")] },
  });
  await fireEvent.click(submitBtn);
  await waitFor(() => expect(downloads).toHaveLength(1));
  expect(downloads[0]!.download).toBe("recipient.zip");
  expect(packageBuilds).toHaveLength(1);
  expect(packageBuilds[0]).toMatchObject({
    documents: [
      { allocation_id: secondAlloc, review_sha256: second.review.sha256 },
      { allocation_id: firstAlloc, review_sha256: first.review.sha256 },
    ],
  });

  // Cover sheet action appears after the ZIP starts and downloads matching Markdown.
  let savedCoverMarkdown = "";
  vi.spyOn(URL, "createObjectURL").mockImplementation((blob) => {
    void (blob as Blob).text().then((text) => {
      savedCoverMarkdown = text;
    });
    return "blob:batch-cover-sheet";
  });
  vi.spyOn(URL, "revokeObjectURL").mockImplementation(() => {});
  const coverBtn = await within(batchSection).findByRole("button", { name: "Save cover sheet" });
  await fireEvent.click(coverBtn);
  expect(downloads).toHaveLength(2);
  expect(downloads[1]).toEqual({
    href: "blob:batch-cover-sheet",
    download: "recipient-cover-sheet.md",
  });
  await waitFor(() => expect(savedCoverMarkdown).toContain("# Delivery Cover Sheet"));
  expect(savedCoverMarkdown).toContain("| 1 | `ACME000020` |");
  expect(savedCoverMarkdown).toContain("| 2 | `ACME000010` |");

  // Reordering clears the stale cover sheet button until the new batch is built.
  await fireEvent.click(
    within(selectedList).getByRole("button", { name: "Move ACME000010–ACME000010 up" }),
  );
  expect(within(batchSection).queryByRole("button", { name: "Save cover sheet" })).toBeNull();
});
