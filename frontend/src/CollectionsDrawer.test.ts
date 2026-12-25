import { afterEach, describe, expect, it, vi } from "vite-plus/test";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/svelte";
import CollectionsDrawer from "./CollectionsDrawer.svelte";

const collectionID = "11111111-1111-4111-8111-111111111111";
const versionID = "22222222-2222-4222-8222-222222222222";
const collection = {
  id: collectionID,
  source_kind: "cli",
  source_description: "/synthetic/drop/discovery",
  started_at: "2026-09-09T14:30:00Z",
  file_count: 2,
  total_bytes: 4096,
  label: "Discovery batch",
  label_revision: 3,
  label_updated_at: "2026-09-09T14:31:00Z",
};
const member = {
  id: 42,
  parent_id: 7,
  name: "report.txt",
  kind: "file" as const,
  path: "/Archive/report.txt",
  current_version_id: versionID,
  blob_hash: "a".repeat(64),
  size: 2048,
  revision: 5,
  created_at: "2026-09-09T14:30:00Z",
  modified_at: "2026-09-09T14:30:00Z",
};
const members = [
  member,
  {
    ...member,
    id: 43,
    name: "notes.txt",
    path: "/Archive/notes.txt",
    current_version_id: "33333333-3333-4333-8333-333333333333",
    blob_hash: "b".repeat(64),
    size: 1024,
  },
];

const listing = () => Response.json({ items: [collection], total: 1, limit: 100, offset: 0 });

const labelReply = (fields: object = {}, etag = '"3"') =>
  Response.json(
    {
      ingest_id: collectionID,
      label: collection.label,
      revision: 3,
      updated_at: collection.label_updated_at,
      ...fields,
    },
    { headers: { ETag: etag } },
  );

const memberPage = () =>
  Response.json({ collection, items: members, total: 2, limit: 100, offset: 0 });

// The listing, members and label of the one collection.
const collectionReply = (url: string) =>
  url.includes("/members?") ? memberPage() : url.endsWith("/label") ? labelReply() : listing();

const openDrawer = (session = "session", props = {}) =>
  render(CollectionsDrawer, {
    session,
    onclose: vi.fn(),
    onauthfailure: vi.fn(),
    onopenmember: vi.fn(),
    ...props,
  });

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

describe("collections drawer", () => {
  it("changes coverage profiles without reloading collection browsing", async () => {
    Object.defineProperty(HTMLElement.prototype, "scrollIntoView", {
      value: vi.fn(),
      configurable: true,
    });
    const requests: string[] = [];
    vi.spyOn(globalThis, "fetch").mockImplementation(async (input) => {
      const url = String(input);
      requests.push(url);
      if (url.includes("/quality")) {
        if (url.includes("profile=review"))
          return Response.json({ title: "Quality unavailable" }, { status: 503 });
        const chosen = url.includes("profile=archive");
        return Response.json({
          collection: {
            ...collection,
            coverage: {
              configuration: chosen ? "configured" : "profile_required",
              profile: chosen ? "archive" : "",
              profiles: ["archive", "review"],
              profile_fingerprint: chosen ? "a".repeat(64) : "",
              generation_id: "",
              counts: chosen
                ? { complete: 2, partial: 0, failed: 0, unprocessed: 0, none: 0 }
                : null,
            },
          },
          source_fingerprint: "b".repeat(64),
          dimensions: [],
          zero_bytes: 0,
          mismatches: 0,
          duplicate_documents: 0,
          spikes: [],
        });
      }
      return collectionReply(url);
    });
    openDrawer();
    await fireEvent.click(
      await screen.findByRole("button", { name: "Browse import Discovery batch" }),
    );
    await fireEvent.click(screen.getByRole("button", { name: "Quality" }));
    await screen.findByText("Choose a processing profile to see text processing counts.");
    expect(screen.getByRole("combobox", { name: /Coverage profile/ }).ariaLabel).toBe(
      "Coverage profile: Choose a profile",
    );
    await fireEvent.click(screen.getByRole("combobox", { name: /Coverage profile/ }));
    await fireEvent.click(await screen.findByRole("option", { name: "archive" }));
    await screen.findByText("Complete: 2");
    await fireEvent.click(screen.getByRole("combobox", { name: /Coverage profile/ }));
    await fireEvent.click(await screen.findByRole("option", { name: "review" }));
    await screen.findByRole("alert");
    await fireEvent.click(screen.getByRole("combobox", { name: /Coverage profile/ }));
    await fireEvent.click(await screen.findByRole("option", { name: "archive" }));
    await screen.findByText("Complete: 2");
    expect(requests.filter((url) => url.startsWith("/api/v1/collections?"))).toHaveLength(1);
    expect(requests.filter((url) => url.includes("/members?"))).toHaveLength(1);
  });
  it("opens collection quality only after an explicit action", async () => {
    vi.spyOn(globalThis, "fetch").mockImplementation(async (input) => {
      const url = String(input);
      if (url.includes("/quality"))
        return Response.json({
          collection: {
            ...collection,
            coverage: {
              configuration: "unconfigured",
              profile: "",
              profiles: [],
              profile_fingerprint: "",
              generation_id: "",
              counts: null,
            },
          },
          source_fingerprint: "a".repeat(64),
          dimensions: [],
          zero_bytes: 0,
          mismatches: 0,
          duplicate_documents: 0,
          spikes: [],
        });
      return collectionReply(url);
    });
    openDrawer();
    await fireEvent.click(
      await screen.findByRole("button", { name: "Browse import Discovery batch" }),
    );
    expect(screen.queryByRole("region", { name: "Collection quality" })).toBeNull();
    await fireEvent.click(screen.getByRole("button", { name: "Quality" }));
    await screen.findByText("Processing is not configured.");
  });
  it("starts a new query from the exact selected collection identity", async () => {
    vi.spyOn(globalThis, "fetch").mockImplementation(async (input) => {
      const url = String(input);
      return collectionReply(url);
    });
    const onnewquery = vi.fn();
    openDrawer("session", { onnewquery });
    await fireEvent.click(
      await screen.findByRole("button", { name: "Browse import Discovery batch" }),
    );
    await fireEvent.click(await screen.findByRole("button", { name: "Search this import" }));
    expect(onnewquery).toHaveBeenCalledWith(collectionID);
  });
  it("shows supported collection facts and opens an exact direct member", async () => {
    vi.spyOn(globalThis, "fetch").mockImplementation(async (input) => {
      const url = String(input);
      if (url === "/api/v1/collections?limit=100&offset=0") {
        return listing();
      }
      if (url === `/api/v1/collections/${collectionID}/members?limit=100&offset=0`) {
        return memberPage();
      }
      if (url === `/api/v1/collections/${collectionID}/label`) {
        return labelReply();
      }
      throw new Error(`unexpected request: ${url}`);
    });
    const openMember = vi.fn();

    openDrawer("short-lived", { onopenmember: openMember });

    const card = await screen.findByRole("button", {
      name: "Browse import Discovery batch",
    });
    expect(within(card).getByText(/2 documents/)).toBeTruthy();
    expect(within(card).getByText(/4.00 KiB/)).toBeTruthy();
    expect(screen.getByTitle("/synthetic/drop/discovery")).toBeTruthy();
    expect(screen.queryByText(/successful/i)).toBeNull();

    await fireEvent.click(card);
    expect(await screen.findByRole("heading", { name: "Documents" })).toBeTruthy();
    expect(await screen.findByText(/^2 documents/)).toBeTruthy();
    const open = await screen.findByRole("button", {
      name: "Open document /Archive/report.txt",
    });
    await fireEvent.click(open);
    expect(openMember.mock.calls[0]?.[0]).toEqual(member);
  });

  it("keeps a conflicting label draft until an explicit reload and clear", async () => {
    const requests: RequestInit[] = [];
    let labelReads = 0;
    let labelWrites = 0;
    vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init = {}) => {
      const url = String(input);
      if (url === "/api/v1/collections?limit=100&offset=0") {
        return listing();
      }
      if (url.endsWith("/members?limit=100&offset=0")) {
        return memberPage();
      }
      if (url.endsWith("/label") && init.method === "PUT") {
        requests.push(init);
        labelWrites += 1;
        if (labelWrites === 1) {
          return Response.json(
            { code: "stale_revision", detail: "Label changed elsewhere" },
            { status: 412 },
          );
        }
        return labelReply({ label: null, revision: 5, updated_at: "2026-09-09T15:00:00Z" }, '"5"');
      }
      if (url.endsWith("/label")) {
        labelReads += 1;
        return labelReads === 1
          ? labelReply()
          : labelReply(
              { label: "Externally labeled", revision: 4, updated_at: "2026-09-09T14:45:00Z" },
              '"4"',
            );
      }
      throw new Error(`unexpected request: ${url}`);
    });

    openDrawer("short-lived");
    await fireEvent.click(
      await screen.findByRole("button", { name: "Browse import Discovery batch" }),
    );
    const input = await screen.findByRole("textbox", { name: "Import label" });
    await fireEvent.input(input, { target: { value: "Keep this draft" } });
    await fireEvent.click(screen.getByRole("button", { name: "Save label" }));

    expect((await screen.findByRole("alert")).textContent).toContain("Label changed elsewhere");
    expect((input as HTMLInputElement).value).toBe("Keep this draft");
    expect(labelWrites).toBe(1);

    await fireEvent.click(screen.getByRole("button", { name: "Reload label" }));
    expect(await screen.findByDisplayValue("Externally labeled")).toBeTruthy();
    await fireEvent.click(screen.getByRole("button", { name: "Clear" }));
    expect(await screen.findByRole("heading", { name: "Unlabeled import 11111111" })).toBeTruthy();
    expect(new Headers(requests[1]?.headers).get("If-Match")).toBe('"4"');
    expect(JSON.parse(String(requests[1]?.body))).toEqual({ label: null });
  });

  it("removes the previous session's collection while the new session loads", async () => {
    let resolveFresh!: (response: Response) => void;
    const fresh = new Promise<Response>((resolve) => {
      resolveFresh = resolve;
    });
    vi.spyOn(globalThis, "fetch").mockImplementation(async (_input, init) => {
      const session = new Headers(init?.headers).get("X-Docbank-Web-Session");
      if (session === "old-session") {
        return listing();
      }
      if (session === "fresh-session") return fresh;
      throw new Error(`unexpected session: ${session}`);
    });

    const view = openDrawer("old-session");
    await screen.findByRole("button", { name: "Browse import Discovery batch" });

    await view.rerender({ session: "fresh-session" });
    await waitFor(() => {
      expect(screen.queryByRole("button", { name: "Browse import Discovery batch" })).toBeNull();
    });
    expect(screen.getByText("Loading…")).toBeTruthy();

    resolveFresh(Response.json({ items: [], total: 0, limit: 100, offset: 0 }));
    expect(await screen.findByText(/No imports yet/)).toBeTruthy();
  });
});

const urlFetch = {
  version: 1,
  requested_url: "https://example.com/filing.pdf?edition=1",
  final_url: "https://example.com/filing.pdf",
  fetched_at: "2026-10-01T12:34:56Z",
};
it.each([
  {
    source: {
      ...collection,
      source_description: String.raw`["/synthetic/\a", "/synthetic/\\U0001f4c4"]`,
    },
    display: String.raw`["/synthetic/\a", "/synthetic/\\U0001f4c4"]`,
  },
  {
    source: {
      ...collection,
      source_description: String.raw`["/synthetic/reports", "/synthetic/reports"]`,
    },
    display: String.raw`["/synthetic/reports", "/synthetic/reports"]`,
  },
  {
    source: {
      ...collection,
      source_kind: "url",
      source_description: JSON.stringify(urlFetch),
      url_fetch: urlFetch,
    },
    display: urlFetch.requested_url,
  },
])("shows the source description: $display", async ({ source, display }) => {
  vi.spyOn(globalThis, "fetch").mockImplementation(async (input) => {
    if (String(input).includes("/members?"))
      return Response.json({ collection: source, items: [], total: 0, limit: 100, offset: 0 });
    if (String(input).endsWith("/label")) return labelReply();
    return Response.json({ items: [source], total: 1, limit: 100, offset: 0 });
  });
  openDrawer("synthetic");
  const row = await screen.findByRole("button", { name: "Browse import Discovery batch" });
  expect(row.getAttribute("title")).toBe(display);
  await fireEvent.click(row);
  expect(await screen.findByText(display)).toBeTruthy();
});
