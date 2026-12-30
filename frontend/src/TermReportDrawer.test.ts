import { afterEach, beforeEach, expect, it, vi } from "vite-plus/test";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/svelte";
import TermReportDrawer from "./TermReportDrawer.svelte";
import { drawerPage } from "./drawerNavigation.js";
import { problem } from "./test-response.js";
import { formatDate } from "./format.js";
import { readFileSync } from "node:fs";

beforeEach(() => {
  localStorage.clear();
  Object.defineProperty(Element.prototype, "scrollIntoView", {
    configurable: true,
    value: vi.fn(),
  });
});
afterEach(() => Reflect.deleteProperty(Element.prototype, "scrollIntoView"));

const collectionID = "11111111-1111-4111-8111-111111111111";
const original = {
  version: 1,
  all_documents: true,
  timezone: "UTC",
  coverage_mode: "available_only",
  terms: [
    {
      number: 1,
      expression: "alpha",
      syntax: "simple",
      dates: { start: "2024-01-01", end: "2026-12-31" },
    },
  ],
};
const oldSummary = {
  id: "a".repeat(48),
  state: "complete",
  observed_at: "2026-09-20T12:00:00Z",
  expires_at: "2026-09-20T12:30:00Z",
  terms: original.terms,
  counts: [
    {
      hits: 1,
      hits_plus_family: 1,
      unique_hits: 1,
      unique_families: 1,
      unique_hits_plus_family: 1,
    },
  ],
  coverage: {
    scoped: 1,
    searchable: 1,
    missing_text: 0,
    incomplete_families: 0,
    fallback_dates: 0,
  },
  unresolved_dates: 0,
};
const collection = {
  id: collectionID,
  source_kind: "cli",
  source_description: "Synthetic import",
  started_at: "2026-09-20T12:00:00Z",
  file_count: 1,
  total_bytes: 12,
  label: "New source",
  label_revision: 1,
  label_updated_at: "2026-09-20T12:00:00Z",
};
const json = (value: unknown) =>
  new Response(JSON.stringify(value), { headers: { "Content-Type": "application/json" } });

const coverageMessage =
  "The report didn't run because some documents have no searchable text or incomplete relationships. Open Options and choose Count available text to run it with those gaps shown in the coverage counts.";

afterEach(() => {
  cleanup();
  vi.useRealTimers();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  document.querySelector('meta[name="docbank-base-path"]')?.remove();
});

it("explains incomplete coverage on creation", async () => {
  vi.spyOn(globalThis, "fetch").mockImplementation(async (url, init) =>
    String(url).startsWith("/api/v1/collections?")
      ? json({ items: [], total: 0, offset: 0, limit: 100 })
      : init?.method === "GET"
        ? json({ items: [], total: 0 })
        : problem(422, "Server detail", "incomplete_coverage"),
  );
  render(TermReportDrawer, {
    session: "session",
    initialExpression: "billing",
    onclose: vi.fn(),
    onauthfailure: vi.fn(),
  });
  await fireEvent.click(screen.getByRole("button", { name: "Create report" }));
  expect(await screen.findByRole("alert")).toHaveProperty("textContent", coverageMessage);
});

it("preserves the detail of other report errors", async () => {
  vi.spyOn(globalThis, "fetch").mockImplementation(async (url, init) =>
    String(url).startsWith("/api/v1/collections?")
      ? json({ items: [], total: 0, offset: 0, limit: 100 })
      : init?.method === "GET"
        ? json({ items: [], total: 0 })
        : problem(422, "Other detail", "other_error"),
  );
  render(TermReportDrawer, {
    session: "session",
    initialExpression: "billing",
    onclose: vi.fn(),
    onauthfailure: vi.fn(),
  });
  await fireEvent.click(screen.getByRole("button", { name: "Create report" }));
  expect(await screen.findByRole("alert")).toHaveProperty("textContent", "Other detail");
});

it.each([false, true])("explains revision coverage (open=%s)", async (formOpen) => {
  vi.stubGlobal(
    "ResizeObserver",
    class {
      observe() {}
      unobserve() {}
      disconnect() {}
    },
  );
  const document = { node_id: 1, version_id: "v1", sha256: "a".repeat(64) };
  const candidate = {
    id: "date-1",
    document,
    role: "document_date",
    raw: "2026-01-15",
    source_class: "content",
    locator: { evidence_sha256: "b".repeat(64), start_byte: 0, end_byte: 10 },
  };
  const requests: Record<string, unknown>[] = [];
  const terms = [original.terms[0], { ...original.terms[0], number: 2, expression: "beta" }];
  vi.spyOn(globalThis, "fetch").mockImplementation(async (url, init) => {
    const path = String(url);
    if (path.startsWith("/api/v1/collections?"))
      return json({ items: [], total: 0, offset: 0, limit: 100 });
    if (init?.method === "GET") return json({ items: [], total: 0 });
    if (path.endsWith("/dates"))
      return json({
        members: [{ document, selection: {}, candidates_complete: true, candidates: [candidate] }],
      });
    if (path.endsWith("/revisions")) return problem(422, "Server detail", "incomplete_coverage");
    requests.push(JSON.parse(String(init?.body)));
    return json({ ...oldSummary, terms, state: "needs_review", unresolved_dates: 1 });
  });
  render(TermReportDrawer, {
    props: {
      session: "session",
      initialExpression: "billing",
      onclose: vi.fn(),
      onauthfailure: vi.fn(),
    },
    context: new Map([[drawerPage, true]]),
  });
  await fireEvent.click(screen.getByRole("button", { name: "Run report" }));
  await fireEvent.click(screen.getByRole("button", { name: "Create report" }));
  const review = await screen.findByRole("button", { name: "Review dates" });
  await waitFor(() => expect(review.hasAttribute("disabled")).toBe(false));
  if (!formOpen) await fireEvent.click(screen.getByRole("button", { name: "Cancel" }));
  await fireEvent.click(review);
  await fireEvent.click(await screen.findByRole("radio", { name: /2026-01-15/ }));
  await fireEvent.input(screen.getByRole("textbox", { name: "Reason" }), {
    target: { value: "Checked the source" },
  });
  await fireEvent.click(
    screen.getByRole("button", { name: "Create report with these date choices" }),
  );
  expect(await screen.findByRole("alert")).toHaveProperty(
    "textContent",
    `This report can't be revised because some documents have no searchable text or incomplete relationships. In Recent reports, choose Use as draft on the 2024-01-01 to 2026-12-31 report run ${formatDate(oldSummary.observed_at)}, open Options, choose Count available text, and create a new report. You'll review the dates again.`,
  );
  expect(screen.getByRole("radio", { name: /2026-01-15/ })).toHaveProperty("checked", true);
  expect(screen.getByRole("textbox", { name: "Reason" })).toHaveProperty(
    "value",
    "Checked the source",
  );
  if (formOpen) {
    await fireEvent.click(screen.getByText("Options", { exact: true }));
    await fireEvent.click(screen.getByRole("combobox", { name: /^Missing information:/ }));
    await fireEvent.click(screen.getByRole("option", { name: "Count available text" }));
    await fireEvent.click(screen.getByRole("button", { name: "Create report" }));
    await waitFor(() => expect(requests).toHaveLength(2));
    expect(requests[1]).toMatchObject({ coverage_mode: "available_only" });
    expect(requests[1]).toMatchObject({ date_choices: [] });
  }
});

it.each(["", "/archive"])("downloads report CSV and bundles under mount %s", async (basePath) => {
  const meta = document.createElement("meta");
  meta.name = "docbank-base-path";
  meta.content = basePath;
  document.head.append(meta);
  const formats: string[] = [];
  vi.spyOn(globalThis, "fetch").mockImplementation(async (url, init) => {
    const path = String(url);
    if (
      init?.method === "GET" &&
      (path.startsWith(`${basePath}/api/v1/collections?`) ||
        path.startsWith(`${basePath}/api/v1/search-exports?`))
    )
      return json({ items: [], total: 0 });
    if (init?.method === "POST" && path === `${basePath}/api/v1/search-exports`)
      return json(oldSummary);
    if (
      init?.method === "POST" &&
      path === `${basePath}/api/v1/search-exports/${oldSummary.id}/download`
    ) {
      const { format } = JSON.parse(String(init.body));
      formats.push(format);
      return json({ url: `/api/daemon/web-download/file?ticket=${format}-ticket` });
    }
    throw new Error(`Unexpected request: ${init?.method} ${path}`);
  });
  const clicked: (string | null)[] = [];
  vi.spyOn(HTMLAnchorElement.prototype, "click").mockImplementation(function (
    this: HTMLAnchorElement,
  ) {
    clicked.push(this.getAttribute("href"));
  });
  render(TermReportDrawer, {
    session: "session",
    initialExpression: "alpha",
    onclose: vi.fn(),
    onauthfailure: vi.fn(),
  });
  await fireEvent.click(screen.getByRole("button", { name: "Create report" }));
  const csv = await screen.findByRole("button", { name: "Download CSV" });
  await waitFor(() => expect(csv.hasAttribute("disabled")).toBe(false));
  await fireEvent.click(csv);
  await waitFor(() =>
    expect(clicked).toEqual([`${basePath}/api/daemon/web-download/file?ticket=csv-ticket`]),
  );
  const bundle = screen.getByRole("button", { name: "Download evidence ZIP" });
  await waitFor(() => expect(bundle.hasAttribute("disabled")).toBe(false));
  await fireEvent.click(bundle);
  await waitFor(() =>
    expect(clicked).toEqual([
      `${basePath}/api/daemon/web-download/file?ticket=csv-ticket`,
      `${basePath}/api/daemon/web-download/file?ticket=bundle-ticket`,
    ]),
  );
  expect(formats).toEqual(["csv", "bundle"]);
});

it("merges continued date evidence into one document card and retains its choice", async () => {
  vi.stubGlobal(
    "ResizeObserver",
    class {
      observe() {}
      unobserve() {}
      disconnect() {}
    },
  );
  const document = { node_id: 1, version_id: "v1", sha256: "a".repeat(64) };
  const laterDocument = { node_id: 2, version_id: "v2", sha256: "b".repeat(64) };
  const candidate = {
    id: "date-1",
    document,
    role: "document_date",
    raw: "2026-01-15",
    source_class: "content",
    locator: { evidence_sha256: "c".repeat(64), start_byte: 0, end_byte: 10 },
  };
  vi.spyOn(globalThis, "fetch").mockImplementation(async (url, init) => {
    const path = String(url);
    if (path.startsWith("/api/v1/collections?") || init?.method === "GET")
      return json({ items: [], total: 0 });
    if (path.endsWith("/dates")) {
      const { cursor } = JSON.parse(String(init?.body));
      return cursor
        ? json({
            members: [
              {
                document,
                selection: {},
                candidates_complete: true,
                candidates: [{ ...candidate, id: "date-2", raw: "2026-02-16" }],
              },
              {
                document: laterDocument,
                selection: {},
                candidates_complete: true,
                candidates: [
                  { ...candidate, id: "date-3", document: laterDocument, raw: "2026-03-17" },
                ],
              },
            ],
          })
        : json({
            members: [
              { document, selection: {}, candidates_complete: false, candidates: [candidate] },
            ],
            next_cursor: "continued-document",
          });
    }
    return json({ ...oldSummary, state: "needs_review", unresolved_dates: 2 });
  });
  render(TermReportDrawer, {
    session: "session",
    initialExpression: "alpha",
    onclose: vi.fn(),
    onauthfailure: vi.fn(),
  });
  await fireEvent.click(screen.getByRole("button", { name: "Create report" }));
  const review = await screen.findByRole("button", { name: "Review dates" });
  await waitFor(() => expect(review.hasAttribute("disabled")).toBe(false));
  await fireEvent.click(review);
  await fireEvent.click(await screen.findByRole("radio", { name: /2026-01-15/ }));
  await fireEvent.input(screen.getByRole("textbox", { name: "Reason" }), {
    target: { value: "Checked the first source date" },
  });
  await fireEvent.click(screen.getByRole("button", { name: "Load more dates" }));
  expect(await screen.findByText("Document 2")).toBeTruthy();
  expect(screen.getAllByText("Document 1")).toHaveLength(1);
  const firstCard = screen.getByRole("group", { name: "Document 1" });
  expect(within(firstCard).getByRole("radio", { name: /2026-01-15/ })).toHaveProperty(
    "checked",
    true,
  );
  expect(within(firstCard).getByRole("radio", { name: /2026-02-16/ })).toBeTruthy();
  expect(within(firstCard).getByRole("textbox", { name: "Reason" })).toHaveProperty(
    "value",
    "Checked the first source date",
  );
  expect(screen.queryByRole("button", { name: "Load more dates" })).toBeNull();

  await fireEvent.click(screen.getByRole("radio", { name: /2026-03-17/ }));
  await fireEvent.click(screen.getByRole("button", { name: "Review dates" }));
  await waitFor(() => expect(screen.queryByText("Document 2")).toBeNull());
  await fireEvent.click(
    screen.getByRole("button", { name: "Create report with these date choices" }),
  );
  expect(screen.getByRole("alert").textContent).toBe(
    "Give a reason for document 2. Select Load more dates to show it.",
  );
});

it.each([false, true])(
  "preserves date interpretation evidence (rendition=%s)",
  async (rendition) => {
    vi.stubGlobal(
      "ResizeObserver",
      class {
        observe() {}
        unobserve() {}
        disconnect() {}
      },
    );
    const document = { node_id: 1, version_id: "v1", sha256: "a".repeat(64) };
    const candidate = {
      id: "date-1",
      document: { node_id: 2, version_id: "v2", sha256: "b".repeat(64) },
      role: "document_date",
      raw: rendition ? String.raw`01\/02\/2026` : "01/02/2026",
      source_class: "content",
      rejection: "ambiguous_numeric_date",
      locator: {
        rendition_id: rendition ? "retained-markdown" : undefined,
        evidence_sha256: "b".repeat(64),
        start_byte: 0,
        end_byte: rendition ? 12 : 10,
      },
    };
    const revisions: { choices: unknown[] }[] = [];
    vi.spyOn(globalThis, "fetch").mockImplementation(async (url, init) => {
      const path = String(url);
      if (path.startsWith("/api/v1/collections?")) return json({ items: [], total: 0 });
      if (init?.method === "GET") return json({ items: [], total: 0 });
      if (path.endsWith("/dates"))
        return json({
          members: [
            {
              document,
              selection: {},
              candidates_complete: true,
              candidates: [
                candidate,
                { ...candidate, id: "date-2", raw: "2026-02-31", rejection: "invalid_date" },
                {
                  ...candidate,
                  id: "date-3",
                  raw: rendition ? String.raw`2026\-01\-15` : "2026-01-15",
                  rejection: "",
                },
              ],
            },
          ],
        });
      if (path.endsWith("/revisions")) {
        revisions.push(JSON.parse(String(init?.body)));
        return json(oldSummary);
      }
      return json({ ...oldSummary, state: "needs_review", unresolved_dates: 1 });
    });
    render(TermReportDrawer, {
      session: "session",
      initialExpression: "alpha",
      onclose: vi.fn(),
      onauthfailure: vi.fn(),
    });
    await fireEvent.click(screen.getByRole("button", { name: "Create report" }));
    const review = await screen.findByRole("button", { name: "Review dates" });
    await waitFor(() => expect(review.hasAttribute("disabled")).toBe(false));
    await fireEvent.click(review);
    await fireEvent.click(await screen.findByRole("radio", { name: /01\/02\/2026/ }));
    await fireEvent.input(screen.getByRole("textbox", { name: "Reason" }), {
      target: { value: "Checked the source date" },
    });
    await fireEvent.click(
      screen.getByRole("button", { name: "Create report with these date choices" }),
    );
    expect(await screen.findByRole("alert")).toHaveProperty(
      "textContent",
      "Enter a reviewed date and source timezone for document 1.",
    );
    expect(revisions).toHaveLength(0);
    expect(screen.getByRole("radio", { name: /2026-02-31/ }).hasAttribute("disabled")).toBe(true);
    await fireEvent.input(screen.getByRole("textbox", { name: "Reviewed date" }), {
      target: { value: "2026-01-02" },
    });
    await fireEvent.input(screen.getByRole("textbox", { name: "Source timezone" }), {
      target: { value: "UTC" },
    });
    await fireEvent.click(
      screen.getByRole("button", { name: "Create report with these date choices" }),
    );
    await waitFor(() => expect(revisions).toHaveLength(1));
    expect(revisions[0].choices[0]).toMatchObject({
      document: candidate.document,
      action: "interpret",
      reviewed_date: "2026-01-02",
      reviewed_timezone: "UTC",
      candidate_id: "date-1",
      evidence_sha256: "b".repeat(64),
    });
    await waitFor(() =>
      expect(screen.getByRole("button", { name: "Review dates" }).hasAttribute("disabled")).toBe(
        false,
      ),
    );
    await fireEvent.click(screen.getByRole("button", { name: "Review dates" }));
    await fireEvent.click(await screen.findByRole("radio", { name: /2026-01-15/ }));
    expect(screen.queryByRole("option", { name: "Interpret source date" })).toBeNull();
    await fireEvent.input(screen.getByRole("textbox", { name: "Reason" }), {
      target: { value: "Retain source date" },
    });
    await fireEvent.click(screen.getByRole("combobox", { name: /^Action/ }));
    await fireEvent.click(screen.getByRole("option", { name: "Reclassify role" }));
    await fireEvent.click(screen.getByRole("combobox", { name: /^Reviewed role/ }));
    await fireEvent.click(screen.getByRole("option", { name: "created" }));
    await fireEvent.click(screen.getByRole("combobox", { name: /^Action/ }));
    await fireEvent.click(screen.getByRole("option", { name: "Select source date" }));
    await fireEvent.click(
      screen.getByRole("button", { name: "Create report with these date choices" }),
    );
    await waitFor(() => expect(revisions).toHaveLength(2));
    expect(revisions[1].choices[0]).toMatchObject({
      action: "select",
      document: candidate.document,
    });
    expect(revisions[1].choices[0]).not.toHaveProperty("reviewed_role");
  },
);

it("distinguishes recent reports with the same expression by their date ranges", async () => {
  const style = document.createElement("style");
  style.textContent = readFileSync("src/toolForm.css", "utf8");
  document.head.append(style);
  try {
    const earlier = { ...original.terms[0], dates: { start: "2023-01-01", end: "2023-12-31" } };
    const terms = [
      original.terms[0],
      { ...original.terms[0], number: 2, expression: "beta" },
      { ...earlier, number: 3, expression: "gamma" },
    ];
    vi.spyOn(globalThis, "fetch").mockImplementation(async (url) =>
      String(url).startsWith("/api/v1/collections?")
        ? json({ items: [], total: 0 })
        : json({
            items: [
              { request: { ...original, terms }, summary: { ...oldSummary, terms } },
              {
                request: { ...original, terms: [earlier] },
                summary: { ...oldSummary, id: "b".repeat(48), terms: [earlier] },
              },
            ],
            total: 2,
          }),
    );
    render(TermReportDrawer, {
      session: "session",
      initialExpression: "",
      onclose: vi.fn(),
      onauthfailure: vi.fn(),
    });
    const history = screen.getByRole("region", { name: "Recent reports" });
    const rows = await within(history).findAllByRole("listitem");
    expect(rows).toHaveLength(2);
    expect(rows[0].textContent).toContain("2024-01-01 to 2026-12-31");
    expect(rows[0].textContent).toContain("2023-01-01 to 2023-12-31");
    expect(rows[0].textContent!.match(/2024-01-01 to 2026-12-31/g)).toHaveLength(1);
    expect(rows[1].textContent).toContain("2023-01-01 to 2023-12-31");
    const details = rows[0].querySelector(".tool-row-wrap")!;
    expect(getComputedStyle(details).whiteSpace).not.toBe("nowrap");
  } finally {
    style.remove();
  }
});

it("loads a prior request, changes its source, and sends a fresh run without old review choices", async () => {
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
  const submitted: unknown[] = [];
  let datesLoaded = false;
  vi.spyOn(globalThis, "fetch").mockImplementation(async (url, init) => {
    const path = String(url);
    if (path.startsWith("/api/v1/collections?"))
      return json({ items: [collection], total: 1, limit: 100, offset: 0 });
    if (path.startsWith("/api/v1/search-exports?") && init?.method === "GET") {
      return json({
        items: [
          { request: { ...original, date_choices: [{ action: "select" }] }, summary: oldSummary },
        ],
        total: 1,
      });
    }
    if (path === "/api/v1/search-exports" && init?.method === "POST") {
      submitted.push(JSON.parse(String(init.body)));
      return json({ ...oldSummary, id: "b".repeat(48), observed_at: "2026-09-20T13:00:00Z" });
    }
    if (path.endsWith("/dates") && init?.method === "POST") {
      datesLoaded = true;
      return json({ members: [], next_cursor: "" });
    }
    throw new Error(`unexpected request ${path}`);
  });
  render(TermReportDrawer, {
    session: "session",
    initialExpression: "",
    onclose: vi.fn(),
    onauthfailure: vi.fn(),
  });
  await fireEvent.click(await screen.findByRole("button", { name: "Use as draft" }));
  const attachmentNote = "Email attachments aren't included.";
  expect(screen.queryByText(attachmentNote)).toBeNull();
  await fireEvent.click(screen.getByRole("radio", { name: "Selected imports" }));
  expect(screen.getByText(attachmentNote)).toBeTruthy();
  await fireEvent.click(await screen.findByRole("checkbox", { name: /New source/ }));
  await fireEvent.click(screen.getByRole("button", { name: "Create report" }));
  await waitFor(() => expect(submitted).toHaveLength(1));
  expect(submitted[0]).toMatchObject({
    all_documents: false,
    collection_ids: [collectionID],
    timezone: "UTC",
    terms: original.terms,
    date_choices: [],
  });
  expect(submitted[0]).not.toHaveProperty("counts");
  const preview = await screen.findByRole("table", { name: "Search report counts" });
  expect(within(preview).getByText("Terms")).toBeTruthy();
  expect(within(preview).getByText("Date range")).toBeTruthy();
  const reviewButton = screen.getByRole("button", { name: "Review dates" });
  await waitFor(() => expect(reviewButton.hasAttribute("disabled")).toBe(false));
  await fireEvent.click(reviewButton);
  await waitFor(() => expect(datesLoaded).toBe(true));
  await fireEvent.input(screen.getByRole("textbox", { name: "Expression for term 1" }), {
    target: { value: "beta" },
  });
  expect(await screen.findByText(/These counts use your previous search/)).toBeTruthy();
});

it("keeps selected history fixed, clears review choices, and explains date-scoped counts and conflicts", async () => {
  vi.stubGlobal(
    "ResizeObserver",
    class {
      observe() {}
      unobserve() {}
      disconnect() {}
    },
  );
  const documents = [
    { node_id: 1, version_id: "20000000-0000-4000-8000-000000000001", sha256: "a".repeat(64) },
    { node_id: 2, version_id: "20000000-0000-4000-8000-000000000002", sha256: "b".repeat(64) },
  ];
  const submitted: unknown[] = [];
  vi.spyOn(globalThis, "fetch").mockImplementation(async (url, init) => {
    if (String(url).startsWith("/api/v1/collections?")) return json({ items: [], total: 0 });
    if (init?.method === "GET")
      return json({
        items: [
          {
            request: {
              ...original,
              all_documents: false,
              selected_documents: { documents },
              date_choices: [{ action: "select" }],
            },
            summary: oldSummary,
          },
        ],
        total: 1,
      });
    submitted.push(JSON.parse(String(init?.body)));
    return submitted.length === 1
      ? json(oldSummary)
      : new Response(
          JSON.stringify({ code: "report_selection_changed", detail: "Selection changed" }),
          { status: 409, headers: { "Content-Type": "application/problem+json" } },
        );
  });
  render(TermReportDrawer, {
    session: "session",
    initialExpression: "",
    onclose: vi.fn(),
    onauthfailure: vi.fn(),
  });
  await fireEvent.click(await screen.findByRole("button", { name: "Use as draft" }));
  expect(screen.getAllByText(/Selected documents \(2\)/).length).toBeGreaterThan(0);
  expect(screen.queryByRole("radio", { name: "All documents" })).toBeNull();
  await fireEvent.click(screen.getByRole("button", { name: "Create report" }));
  await waitFor(() => expect(submitted).toHaveLength(1));
  expect(submitted[0]).toMatchObject({
    all_documents: false,
    selected_documents: { documents },
    date_choices: [],
  });
  expect(await screen.findByText(/1 in date ranges · 1 searchable/)).toBeTruthy();
  await fireEvent.input(screen.getByRole("textbox", { name: "Expression for term 1" }), {
    target: { value: "beta" },
  });
  expect(await screen.findByText(/These counts use your previous search/)).toBeTruthy();
  await waitFor(() =>
    expect(screen.getByRole("button", { name: "Create report" }).hasAttribute("disabled")).toBe(
      false,
    ),
  );
  await fireEvent.click(screen.getByRole("button", { name: "Create report" }));
  const conflict = await screen.findByRole("region", { name: "Selected documents changed" });
  expect(within(conflict).getByRole("status").textContent).toContain(
    "The report didn't run. Some selected documents have a different version or are no longer available.",
  );
  expect(submitted).toHaveLength(2);
});

it("offers Remove only when more than one term exists", async () => {
  vi.spyOn(globalThis, "fetch").mockImplementation(async () =>
    json({ items: [], total: 0, limit: 20, offset: 0 }),
  );
  render(TermReportDrawer, {
    session: "session",
    initialExpression: "alpha",
    onclose: vi.fn(),
    onauthfailure: vi.fn(),
  });
  expect(screen.queryByRole("button", { name: /^Remove term/ })).toBeNull();
  await fireEvent.click(screen.getByRole("button", { name: "Add term" }));
  await fireEvent.click(screen.getByRole("button", { name: "Remove term 1" }));
  expect(screen.queryByRole("button", { name: /^Remove term/ })).toBeNull();
  expect(
    (screen.getByRole("textbox", { name: "Expression for term 2" }) as HTMLInputElement).value,
  ).toBe("");
});

it.each(["beta", ""])(
  "starts a fresh report after canceling a two-term history draft with current search %j",
  async (expression) => {
    const request = {
      ...original,
      all_documents: false,
      collection_ids: [collectionID],
      timezone: "America/New_York",
      terms: [...original.terms, { ...original.terms[0], number: 2, expression: "omega" }],
    };
    vi.spyOn(globalThis, "fetch").mockImplementation(async (input) => {
      if (String(input).startsWith("/api/v1/search-exports?"))
        return json({
          items: [{ request, summary: { ...oldSummary, terms: request.terms } }],
          total: 1,
        });
      return json({ items: [collection], total: 1 });
    });
    const { rerender } = render(TermReportDrawer, {
      props: {
        session: "session",
        initialExpression: "alpha",
        onclose: vi.fn(),
        onauthfailure: vi.fn(),
      },
      context: new Map([[drawerPage, true]]),
    });
    await fireEvent.click(await screen.findByRole("button", { name: "Use as draft" }));
    expect(screen.getByRole("textbox", { name: "Expression for term 2" })).toHaveProperty(
      "value",
      "omega",
    );
    expect(screen.getByText(/^Loaded the /)).toBeTruthy();
    await fireEvent.click(screen.getByRole("button", { name: "Cancel" }));
    expect(screen.queryByText(/^Loaded the /)).toBeNull();
    await rerender({ initialExpression: expression });
    await fireEvent.click(screen.getByRole("button", { name: "Run report" }));
    expect(screen.getByRole("textbox", { name: "Expression for term 1" })).toHaveProperty(
      "value",
      expression,
    );
    expect(screen.queryByRole("textbox", { name: "Expression for term 2" })).toBeNull();
    expect(screen.getByRole("radio", { name: "All documents" }).getAttribute("aria-checked")).toBe(
      "true",
    );
    expect(screen.getByRole("combobox", { name: /^Missing information:/ })).toHaveProperty(
      "textContent",
      expect.stringContaining("Stop report"),
    );
    expect(screen.getByRole("textbox", { name: "Report timezone" })).toHaveProperty("value", "UTC");
    expect(screen.queryByRole("checkbox", { name: /New source/ })).toBeNull();

    await fireEvent.input(screen.getByRole("textbox", { name: "Expression for term 1" }), {
      target: { value: "edited draft" },
    });
    await fireEvent.click(screen.getByRole("button", { name: "Cancel" }));
    await rerender({ initialExpression: "gamma" });
    await fireEvent.click(screen.getByRole("button", { name: "Run report" }));
    expect(screen.getByRole("textbox", { name: "Expression for term 1" })).toHaveProperty(
      "value",
      "gamma",
    );
  },
);

it("defaults a new report to the UTC date when Run report is chosen", async () => {
  vi.useFakeTimers({ toFake: ["Date"] });
  vi.setSystemTime(new Date("2026-09-20T23:59:59Z"));
  vi.spyOn(globalThis, "fetch").mockImplementation(async () => json({ items: [], total: 0 }));
  render(TermReportDrawer, {
    props: {
      session: "session",
      initialExpression: "alpha",
      onclose: vi.fn(),
      onauthfailure: vi.fn(),
    },
    context: new Map([[drawerPage, true]]),
  });

  vi.setSystemTime(new Date("2026-09-21T00:00:01Z"));
  await fireEvent.click(screen.getByRole("button", { name: "Run report" }));
  expect(screen.getByRole("button", { name: "2000-01-01 - 2026-09-21" })).toBeTruthy();
});

it("loads imports for the Searches page only once a report is started", async () => {
  const fetchMock = vi
    .spyOn(globalThis, "fetch")
    .mockImplementation(async (input) =>
      String(input).startsWith("/api/v1/collections?")
        ? json({ items: [collection], total: 1, limit: 100, offset: 0 })
        : json({ items: [], total: 0 }),
    );
  const collectionReads = () =>
    fetchMock.mock.calls.filter(([input]) => String(input).startsWith("/api/v1/collections?"))
      .length;
  render(TermReportDrawer, {
    props: {
      session: "session",
      initialExpression: "alpha",
      onclose: vi.fn(),
      onauthfailure: vi.fn(),
    },
    context: new Map([[drawerPage, true]]),
  });
  expect(await screen.findByText("No reports yet.")).toBeTruthy();
  expect(collectionReads()).toBe(0);

  await fireEvent.click(screen.getByRole("button", { name: "Run report" }));
  await fireEvent.click(screen.getByRole("radio", { name: "Selected imports" }));
  expect(await screen.findByRole("checkbox", { name: /New source/ })).toBeTruthy();
  expect(collectionReads()).toBe(1);
});

it("requires acceptance before using current document versions", async () => {
  const old = {
    node_id: 1,
    version_id: "20000000-0000-4000-8000-000000000001",
    sha256: "a".repeat(64),
  };
  const current = {
    ...old,
    version_id: "20000000-0000-4000-8000-000000000002",
    sha256: "b".repeat(64),
  };
  const trashed = { ...old, node_id: 2 };
  const missing = { ...old, node_id: 3 };
  const submissions: any[] = [];
  vi.spyOn(globalThis, "fetch").mockImplementation(async (url, init) => {
    if (init?.method === "GET") return json({ items: [], total: 0 });
    if (String(url).endsWith("/selection"))
      return json([
        {
          selected: old,
          current,
          name: "changed.txt",
          modified: "2026-09-20T12:00:00Z",
          status: "changed",
        },
        { selected: trashed, name: "trash.txt", status: "trashed" },
        { selected: missing, status: "missing" },
      ]);
    submissions.push(JSON.parse(String(init?.body)));
    if (submissions.length > 1) return json(oldSummary);
    return new Response(
      JSON.stringify({ code: "report_selection_changed", detail: "Selection changed" }),
      { status: 409, headers: { "Content-Type": "application/problem+json" } },
    );
  });
  render(TermReportDrawer, {
    session: "session",
    initialExpression: "alpha",
    initialDocuments: [old, trashed, missing],
    onclose: vi.fn(),
    onauthfailure: vi.fn(),
  });
  await fireEvent.click(screen.getByRole("button", { name: "Create report" }));
  await fireEvent.click(await screen.findByRole("button", { name: "Refresh selection" }));
  expect(await screen.findByText("In trash")).toBeTruthy();
  expect(screen.getByText("No longer available")).toBeTruthy();
  expect(screen.getByRole("button", { name: "Use this selection" })).toHaveProperty(
    "disabled",
    true,
  );
  const checkbox = screen.getByRole("checkbox", { name: "Include current version" });
  expect(checkbox).toHaveProperty("checked", false);
  await fireEvent.click(checkbox);
  await fireEvent.click(screen.getByRole("button", { name: "Use this selection" }));
  expect(submissions).toHaveLength(1);
  expect(screen.getByText("Selection updated")).toBeTruthy();
  expect(
    screen.getByText(
      "1 document now uses its current version. 2 documents were left out. Create the report again.",
    ),
  ).toBeTruthy();
  await fireEvent.click(screen.getByRole("button", { name: "Create report" }));
  await waitFor(() => expect(submissions).toHaveLength(2));
  expect(submissions[1].selected_documents.documents).toEqual([current]);
});

it("shows a selection conflict after editing a term", async () => {
  const document = {
    node_id: 1,
    version_id: "20000000-0000-4000-8000-000000000001",
    sha256: "a".repeat(64),
  };
  let finish!: (response: Response) => void;
  vi.spyOn(globalThis, "fetch").mockImplementation(async (_url, init) => {
    if (init?.method === "GET") return json({ items: [], total: 0 });
    return new Promise<Response>((resolve) => {
      finish = resolve;
    });
  });
  render(TermReportDrawer, {
    session: "session",
    initialExpression: "alpha",
    initialDocuments: [document],
    onclose: vi.fn(),
    onauthfailure: vi.fn(),
  });
  await fireEvent.click(screen.getByRole("button", { name: "Create report" }));
  await fireEvent.input(screen.getByRole("textbox", { name: "Expression for term 1" }), {
    target: { value: "beta" },
  });
  finish(
    new Response(
      JSON.stringify({ code: "report_selection_changed", detail: "Selection changed" }),
      { status: 409, headers: { "Content-Type": "application/problem+json" } },
    ),
  );
  await waitFor(() =>
    expect(screen.getByRole("button", { name: "Create report" })).toHaveProperty("disabled", false),
  );
  expect(screen.getByRole("button", { name: "Refresh selection" })).toBeTruthy();
});

it("rejects an unknown refresh status without changing the selection", async () => {
  const document = {
    node_id: 1,
    version_id: "20000000-0000-4000-8000-000000000001",
    sha256: "a".repeat(64),
  };
  vi.spyOn(globalThis, "fetch").mockImplementation(async (url, init) => {
    if (init?.method === "GET") return json({ items: [], total: 0 });
    if (String(url).endsWith("/selection")) return json([{ selected: document, status: "future" }]);
    return new Response(JSON.stringify({ code: "report_selection_changed" }), {
      status: 409,
      headers: { "Content-Type": "application/problem+json" },
    });
  });
  render(TermReportDrawer, {
    session: "session",
    initialExpression: "alpha",
    initialDocuments: [document],
    onclose: vi.fn(),
    onauthfailure: vi.fn(),
  });
  await fireEvent.click(screen.getByRole("button", { name: "Create report" }));
  await fireEvent.click(await screen.findByRole("button", { name: "Refresh selection" }));
  expect(await screen.findByText(/selection response was incomplete or invalid/)).toBeTruthy();
  expect(screen.queryByRole("button", { name: "Use this selection" })).toBeNull();
});

it("shows paths and both version dates for matching document names", async () => {
  const one = {
    node_id: 1,
    version_id: "20000000-0000-4000-8000-000000000001",
    sha256: "a".repeat(64),
  };
  const two = { ...one, node_id: 2 };
  const current = { ...one, version_id: "20000000-0000-4000-8000-000000000002" };
  vi.spyOn(globalThis, "fetch").mockImplementation(async (url, init) => {
    if (init?.method === "GET") return json({ items: [], total: 0 });
    if (String(url).endsWith("/selection"))
      return json(
        [one, two].map((selected, index) => ({
          selected,
          current: { ...current, node_id: selected.node_id },
          name: "file.txt",
          path: index ? "/two/file.txt" : "/one/file.txt",
          selected_recorded: "2026-01-01T00:00:01Z",
          modified: index ? "2025-01-01T00:00:00Z" : "2026-01-01T00:00:30Z",
          status: "changed",
        })),
      );
    return new Response(JSON.stringify({ code: "report_selection_changed" }), {
      status: 409,
      headers: { "Content-Type": "application/problem+json" },
    });
  });
  render(TermReportDrawer, {
    session: "session",
    initialExpression: "alpha",
    initialDocuments: [one, two],
    onclose: vi.fn(),
    onauthfailure: vi.fn(),
  });
  await fireEvent.click(screen.getByRole("button", { name: "Create report" }));
  await fireEvent.click(await screen.findByRole("button", { name: "Refresh selection" }));
  expect(await screen.findByText("one/file.txt")).toBeTruthy();
  expect(screen.getByText("two/file.txt")).toBeTruthy();
  expect(screen.getByText(/Current: different version/)).toBeTruthy();
  expect(screen.getAllByText(/^Selected: .*Current:/)).toHaveLength(2);
});

it("clears the conflict after a successful rerun", async () => {
  const document = {
    node_id: 1,
    version_id: "20000000-0000-4000-8000-000000000001",
    sha256: "a".repeat(64),
  };
  let attempts = 0;
  vi.spyOn(globalThis, "fetch").mockImplementation(async (_url, init) => {
    if (init?.method === "GET") return json({ items: [], total: 0 });
    if (++attempts > 1) return json(oldSummary);
    return new Response(JSON.stringify({ code: "report_selection_changed" }), {
      status: 409,
      headers: { "Content-Type": "application/problem+json" },
    });
  });
  render(TermReportDrawer, {
    session: "session",
    initialExpression: "alpha",
    initialDocuments: [document],
    onclose: vi.fn(),
    onauthfailure: vi.fn(),
  });
  await fireEvent.click(screen.getByRole("button", { name: "Create report" }));
  await screen.findByRole("button", { name: "Refresh selection" });
  await waitFor(() =>
    expect(screen.getByRole("button", { name: "Create report" })).toHaveProperty("disabled", false),
  );
  await fireEvent.click(screen.getByRole("button", { name: "Create report" }));
  await screen.findByText("Counts ready", { exact: false });
  expect(screen.queryByRole("button", { name: "Refresh selection" })).toBeNull();
});

function openReport(initialExpression = "", page = false) {
  return render(TermReportDrawer, {
    props: { session: "session", initialExpression, onclose: vi.fn(), onauthfailure: vi.fn() },
    context: page ? new Map([[drawerPage, true]]) : undefined,
  });
}
const term2 = () => screen.getByRole("textbox", { name: "Expression for term 2" });

it("restores typed report terms after reopening and clears them once the report runs", async () => {
  vi.spyOn(globalThis, "fetch").mockImplementation(async (_url, init) =>
    init?.method === "POST" ? json(oldSummary) : json({ items: [], total: 0 }),
  );
  openReport();
  await fireEvent.click(screen.getByRole("button", { name: "Add term" }));
  await fireEvent.input(term2(), { target: { value: "beta" } });
  cleanup();
  openReport();
  expect(term2()).toHaveProperty("value", "beta");
  await fireEvent.input(screen.getByRole("textbox", { name: "Expression for term 1" }), {
    target: { value: "alpha" },
  });
  await fireEvent.click(screen.getByRole("button", { name: "Create report" }));
  await screen.findByText("Counts ready", { exact: false });
  cleanup();
  openReport();
  expect(screen.queryByRole("textbox", { name: "Expression for term 2" })).toBeNull();
});

it("restores typed report terms when Run report opens the form, and only Discard clears them", async () => {
  vi.spyOn(globalThis, "fetch").mockResolvedValue(json({ items: [], total: 0 }));
  openReport("", true);
  await fireEvent.click(await screen.findByRole("button", { name: "Run report" }));
  await fireEvent.input(screen.getByRole("textbox", { name: "Expression for term 1" }), {
    target: { value: "typed" },
  });
  await fireEvent.click(screen.getByRole("button", { name: "Cancel" }));
  await fireEvent.click(screen.getByRole("button", { name: "Run report" }));
  expect(screen.getByRole("textbox", { name: "Expression for term 1" })).toHaveProperty(
    "value",
    "typed",
  );
  await fireEvent.click(screen.getByRole("button", { name: "Discard" }));
  await fireEvent.click(screen.getByRole("button", { name: "Run report" }));
  expect(screen.getByRole("textbox", { name: "Expression for term 1" })).toHaveProperty(
    "value",
    "",
  );
  await fireEvent.input(screen.getByRole("textbox", { name: "Expression for term 1" }), {
    target: { value: "kept" },
  });
  cleanup();
  openReport("", true);
  await fireEvent.click(await screen.findByRole("button", { name: "Run report" }));
  expect(screen.getByRole("textbox", { name: "Expression for term 1" })).toHaveProperty(
    "value",
    "kept",
  );
});

it("opens with the expression the caller passed instead of a stored draft", async () => {
  vi.spyOn(globalThis, "fetch").mockResolvedValue(json({ items: [], total: 0 }));
  openReport("old");
  await fireEvent.input(screen.getByRole("textbox", { name: "Expression for term 1" }), {
    target: { value: "stale" },
  });
  cleanup();
  openReport("fresh");
  expect(screen.getByRole("textbox", { name: "Expression for term 1" })).toHaveProperty(
    "value",
    "fresh",
  );
});

it("restores report terms for the same search the report started from", async () => {
  vi.spyOn(globalThis, "fetch").mockResolvedValue(json({ items: [], total: 0 }));
  openReport("alpha");
  await fireEvent.click(screen.getByRole("button", { name: "Add term" }));
  await fireEvent.input(term2(), { target: { value: "beta" } });
  cleanup();
  openReport("alpha");
  expect(term2()).toHaveProperty("value", "beta");
});

it("stores only what was typed, so restored terms get today's dates", async () => {
  const bodies: { terms: { dates: { end: string } }[] }[] = [];
  vi.spyOn(globalThis, "fetch").mockImplementation(async (_url, init) => {
    if (init?.method === "POST") {
      bodies.push(JSON.parse(String(init.body)));
      return json(oldSummary);
    }
    return json({ items: [], total: 0 });
  });
  openReport("alpha");
  await fireEvent.click(screen.getByRole("button", { name: "Add term" }));
  await fireEvent.input(term2(), { target: { value: "beta" } });
  const stored = Object.entries(localStorage).find(([key]) => key.includes("docbank-term-report"));
  expect(stored?.[1]).not.toContain("dates");
  cleanup();
  openReport("alpha");
  await fireEvent.click(screen.getByRole("button", { name: "Create report" }));
  await waitFor(() => expect(bodies).toHaveLength(1));
  expect(bodies[0].terms.map((term) => term.dates.end)).toEqual(
    Array(2).fill(new Date().toISOString().slice(0, 10)),
  );
});

it("keeps terms typed after an earlier report started", async () => {
  let finish!: () => void;
  vi.spyOn(globalThis, "fetch").mockImplementation(async (_url, init) => {
    if (init?.method === "POST")
      return new Promise<Response>((resolve) => {
        finish = () => resolve(json(oldSummary));
      });
    return json({ items: [], total: 0 });
  });
  const first = openReport("alpha");
  await fireEvent.click(screen.getByRole("button", { name: "Add term" }));
  await fireEvent.input(term2(), { target: { value: "beta" } });
  await fireEvent.click(screen.getByRole("button", { name: "Create report" }));
  await waitFor(() => expect(finish).toBeTypeOf("function"));
  first.unmount();
  openReport("alpha");
  await fireEvent.input(term2(), { target: { value: "gamma" } });
  finish();
  await new Promise((resolve) => setTimeout(resolve, 50));
  cleanup();
  openReport("alpha");
  expect(term2()).toHaveProperty("value", "gamma");
});

it("keeps report drafts for two searches independently", async () => {
  vi.spyOn(globalThis, "fetch").mockResolvedValue(json({ items: [], total: 0 }));
  for (const [search, extra] of [
    ["alpha", "beta"],
    ["other", "gamma"],
  ]) {
    openReport(search);
    await fireEvent.click(screen.getByRole("button", { name: "Add term" }));
    await fireEvent.input(term2(), { target: { value: extra } });
    cleanup();
  }
  openReport("alpha");
  expect(term2()).toHaveProperty("value", "beta");
});

it("keeps the previous search draft when history opens a closed form for another search", async () => {
  vi.spyOn(globalThis, "fetch").mockImplementation(async (url) =>
    String(url).startsWith("/api/v1/search-exports?")
      ? json({ items: [{ request: original, summary: oldSummary }], total: 1 })
      : json({ items: [], total: 0 }),
  );
  openReport("alpha");
  await fireEvent.click(screen.getByRole("button", { name: "Add term" }));
  await fireEvent.input(term2(), { target: { value: "alpha draft" } });
  cleanup();

  const report = openReport("alpha", true);
  await report.rerender({ initialExpression: "beta" });
  await fireEvent.click(await screen.findByRole("button", { name: "Use as draft" }));
  await fireEvent.input(screen.getByRole("textbox", { name: "Expression for term 1" }), {
    target: { value: "history edit" },
  });
  cleanup();

  openReport("alpha");
  expect(term2()).toHaveProperty("value", "alpha draft");
  cleanup();
  openReport("beta");
  expect(screen.getByRole("textbox", { name: "Expression for term 1" })).toHaveProperty(
    "value",
    "history edit",
  );
});

it("keeps each search's report draft when the search changes while editing", async () => {
  vi.spyOn(globalThis, "fetch").mockResolvedValue(json({ items: [], total: 0 }));
  openReport("other");
  await fireEvent.click(screen.getByRole("button", { name: "Add term" }));
  await fireEvent.input(term2(), { target: { value: "other draft" } });
  cleanup();

  const report = openReport("alpha", true);
  await fireEvent.click(await screen.findByRole("button", { name: "Run report" }));
  await report.rerender({ initialExpression: "other" });
  await fireEvent.click(screen.getByRole("button", { name: "Add term" }));
  await fireEvent.input(term2(), { target: { value: "alpha draft" } });
  cleanup();

  openReport("other");
  expect(term2()).toHaveProperty("value", "other draft");
});

it("keeps a search's report draft when an unchanged report from another search runs", async () => {
  vi.spyOn(globalThis, "fetch").mockImplementation(async (_url, init) =>
    init?.method === "POST" ? json(oldSummary) : json({ items: [], total: 0 }),
  );
  openReport("alpha");
  await fireEvent.click(screen.getByRole("button", { name: "Add term" }));
  await fireEvent.input(term2(), { target: { value: "beta" } });
  cleanup();
  openReport("other");
  await fireEvent.click(screen.getByRole("button", { name: "Create report" }));
  await screen.findByText("Counts ready", { exact: false });
  cleanup();
  openReport("alpha");
  expect(term2()).toHaveProperty("value", "beta");
});

it("restores typed report options after Escape closes the drawer", async () => {
  vi.spyOn(globalThis, "fetch").mockResolvedValue(json({ items: [], total: 0 }));
  const option = (name: string) => screen.getByRole("textbox", { name });
  openReport("alpha");
  await fireEvent.click(screen.getByText("Options"));
  await fireEvent.input(option("Processing profile"), { target: { value: "scans" } });
  await fireEvent.input(option("Report timezone"), { target: { value: "Europe/Madrid" } });
  await fireEvent.input(option("Fallback source timezone"), { target: { value: "Asia/Tokyo" } });
  cleanup();
  openReport("alpha");
  await fireEvent.click(screen.getByText("Options"));
  expect(option("Processing profile")).toHaveProperty("value", "scans");
  expect(option("Report timezone")).toHaveProperty("value", "Europe/Madrid");
  expect(option("Fallback source timezone")).toHaveProperty("value", "Asia/Tokyo");
  await fireEvent.click(screen.getByRole("button", { name: "Discard" }));
  expect(option("Report timezone")).toHaveProperty("value", "UTC");
});

it("asks before Escape drops a typed date reason", async () => {
  const document = { node_id: 1, version_id: "v1", sha256: "a".repeat(64) };
  const candidate = {
    id: "date-1",
    document,
    role: "document_date",
    raw: "2026-01-15",
    source_class: "content",
    locator: { evidence_sha256: "b".repeat(64), start_byte: 0, end_byte: 10 },
  };
  vi.spyOn(globalThis, "fetch").mockImplementation(async (url, init) => {
    if (String(url).includes("/dates"))
      return json({
        members: [{ document, selection: {}, candidates_complete: true, candidates: [candidate] }],
      });
    if (init?.method === "POST")
      return json({ ...oldSummary, state: "needs_review", unresolved_dates: 1 });
    return json({ items: [], total: 0 });
  });
  const onclose = vi.fn();
  render(TermReportDrawer, {
    session: "session",
    initialExpression: "alpha",
    onclose,
    onauthfailure: vi.fn(),
  });
  await fireEvent.click(screen.getByRole("button", { name: "Create report" }));
  const review = await screen.findByRole("button", { name: "Review dates" });
  await waitFor(() => expect(review).toHaveProperty("disabled", false));
  await fireEvent.click(review);
  await fireEvent.click(await screen.findByRole("radio", { name: /2026-01-15/ }));
  await fireEvent.input(screen.getByRole("textbox", { name: "Reason" }), {
    target: { value: "Checked the source" },
  });
  const escape = () => fireEvent.keyDown(window.document.body, { key: "Escape" });
  await escape();
  const question = await screen.findByRole("dialog", { name: "Discard date choices?" });
  expect(onclose).not.toHaveBeenCalled();
  await fireEvent.click(within(question).getByRole("button", { name: "Keep reviewing" }));
  expect(screen.getByRole("textbox", { name: "Reason" })).toHaveProperty(
    "value",
    "Checked the source",
  );
  await escape();
  await fireEvent.click(await screen.findByRole("button", { name: "Discard choices" }));
  await waitFor(() => expect(onclose).toHaveBeenCalledOnce());
});
