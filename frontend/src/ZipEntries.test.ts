import { createHash } from "node:crypto";
import { afterEach, expect, it, vi } from "vite-plus/test";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/svelte";
import OriginalPreview from "./OriginalPreview.svelte";
import ZipEntries from "./ZipEntries.svelte";
import type { ArchiveEntry } from "./generated/docbank.js";
import type { SelectedSource } from "./selectedSource.js";

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

const archiveVersion = "11111111-1111-4111-8111-111111111111";
const archive: SelectedSource = {
  kind: "live",
  key: `live:7:${archiveVersion}:${"a".repeat(64)}:4096`,
  nodeID: 7,
  mutationRevision: 3,
  versionID: archiveVersion,
  blobHash: "a".repeat(64),
  size: 4096,
  name: "bundle.zip",
  path: "/bundle.zip",
  mimeType: "application/zip",
  modifiedAt: "2026-09-10T12:00:00Z",
};

function entry(path: string, size: number, flags: Partial<ArchiveEntry> = {}): ArchiveEntry {
  return {
    path,
    size,
    modified: "2026-09-10T12:00:00Z",
    directory: false,
    encrypted: false,
    unsupported: false,
    ambiguous: false,
    ...flags,
  };
}

const sha = (bytes: Uint8Array) => createHash("sha256").update(bytes).digest("hex");
const encode = (text: string) => new TextEncoder().encode(text);

function problem(status: number, code: string, detail: string): Response {
  return Response.json(
    { status, code, detail },
    { status, headers: { "Content-Type": "application/problem+json" } },
  );
}

interface Server {
  pages?: Record<number, { items: ArchiveEntry[]; total: number }>;
  contents?: Record<string, Uint8Array>;
  /** Answers to the entry preparation, replacing the verified one. */
  prepare?: (path: string) => Response | undefined;
  /** Bytes served for a ticket in place of the entry's own. */
  tamper?: (path: string, bytes: Uint8Array) => Uint8Array;
  mediaTypes?: Record<string, string>;
  requests: string[];
  prepared: Record<string, unknown>[];
}

function serve(options: Omit<Server, "requests" | "prepared"> = {}): Server {
  const server: Server = { ...options, requests: [], prepared: [] };
  const tickets = new Map<string, string>();
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: string, init?: RequestInit) => {
      const route = input;
      server.requests.push(route);
      if (init?.method === "POST") {
        const request = JSON.parse(init.body as string) as Record<string, unknown>;
        server.prepared.push(request);
        const path = String(request.zip_entry);
        const refusal = server.prepare?.(path);
        if (refusal) return refusal;
        const bytes = server.contents?.[path] ?? new Uint8Array();
        tickets.set(`ticket-${tickets.size}`, path);
        return new Response(
          `${JSON.stringify({
            phase: "ready",
            received: bytes.length,
            total: bytes.length,
            url: `/api/daemon/web-download/file?ticket=ticket-${tickets.size - 1}`,
            name: path.split("/").at(-1),
            version_id: archiveVersion,
            blob_hash: sha(bytes),
          })}\n`,
        );
      }
      const ticket = new URL(route, "http://127.0.0.1").searchParams.get("ticket");
      if (ticket) {
        const path = tickets.get(ticket) ?? "";
        const bytes = server.contents?.[path] ?? new Uint8Array();
        const served = server.tamper?.(path, bytes) ?? bytes;
        return new Response(Uint8Array.from(served).buffer, {
          headers: {
            "Content-Type": server.mediaTypes?.[path] ?? "text/plain; charset=utf-8",
            "Content-Length": String(served.length),
            "Content-Digest": `sha-256=:${createHash("sha256").update(bytes).digest("base64")}:`,
            "X-Docbank-Content-Version": archiveVersion,
            "X-Docbank-Blob-Hash": sha(bytes),
            "X-Docbank-Blob-Size": String(bytes.length),
          },
        });
      }
      const offset = Number(new URL(route, "http://127.0.0.1").searchParams.get("offset") ?? 0);
      const page = server.pages?.[offset];
      if (!page) return problem(404, "not_found", "no such page");
      return Response.json({ ...page, limit: 100, offset });
    }),
  );
  return server;
}

function mount(overrides: Partial<{ source: SelectedSource; onauthfailure: () => void }> = {}) {
  return render(ZipEntries, {
    session: "session",
    source: archive,
    authorizationRevision: 5,
    onauthfailure: vi.fn(),
    ...overrides,
  });
}

it("lists a page with sizes and marks entries that cannot be opened", async () => {
  const server = serve({
    pages: {
      0: {
        total: 4,
        items: [
          entry("notes/a.txt", 11),
          entry("docs/", 0, { directory: true }),
          entry("locked.bin", 2048, { encrypted: true }),
          entry("same.txt", 3, { ambiguous: true }),
        ],
      },
    },
  });
  mount();
  expect(screen.getByText(/Verifying archive/)).toBeTruthy();
  const list = await screen.findByRole("list", { name: "Archive entries" });
  expect(server.requests[0]).toContain("/api/v1/versions/" + archiveVersion + "/zip-entries");
  expect(server.requests[0]).toContain("limit=100");
  expect(server.requests[0]).toContain("offset=0");
  const rows = within(list).getAllByRole("listitem");
  expect(rows).toHaveLength(4);
  expect(within(rows[0]).getByRole("button").textContent).toContain("notes/a.txt");
  expect(within(rows[0]).getByRole("button").textContent).toContain("11 B");
  for (const [index, reason] of [
    [1, "Folder"],
    [2, "Encrypted"],
    [3, "Duplicate path"],
  ] as const) {
    expect(within(rows[index]).queryByRole("button")).toBeNull();
    expect(rows[index].textContent).toContain(reason);
  }
  expect(screen.getByText("4 entries")).toBeTruthy();
  expect(screen.queryByRole("navigation", { name: "Archive entries" })).toBeNull();
});

it("pages through a large archive", async () => {
  const server = serve({
    pages: {
      0: { total: 250, items: [entry("first.txt", 1)] },
      100: { total: 250, items: [entry("second.txt", 1)] },
    },
  });
  mount();
  const pager = await screen.findByRole("navigation", { name: "Archive entries" });
  expect(within(pager).getByText("Entries 1–1 of 250")).toBeTruthy();
  expect(
    (within(pager).getByRole("button", { name: "Previous" }) as HTMLButtonElement).disabled,
  ).toBe(true);
  await fireEvent.click(within(pager).getByRole("button", { name: "Next" }));
  await screen.findByRole("button", { name: /second\.txt/ });
  expect(server.requests.at(-1)).toContain("offset=100");
  expect(screen.getByText("Entries 101–101 of 250")).toBeTruthy();
  expect(screen.queryByRole("button", { name: /first\.txt/ })).toBeNull();
  await fireEvent.click(screen.getByRole("button", { name: "Previous" }));
  await screen.findByRole("button", { name: /first\.txt/ });
});

it("explains an empty archive and a refused one", async () => {
  serve({ pages: { 0: { total: 0, items: [] } } });
  const empty = mount();
  expect(await screen.findByText("This archive has no entries")).toBeTruthy();
  empty.unmount();

  vi.stubGlobal(
    "fetch",
    vi.fn(async () => problem(422, "zip_invalid", "the stored file is not a readable ZIP archive")),
  );
  mount();
  expect(await screen.findByText("the stored file is not a readable ZIP archive")).toBeTruthy();
});

it("hands a revoked session to the app", async () => {
  vi.stubGlobal(
    "fetch",
    vi.fn(async () => problem(401, "unauthorized", "sign in again")),
  );
  const onauthfailure = vi.fn();
  mount({ onauthfailure });
  await waitFor(() => expect(onauthfailure).toHaveBeenCalledOnce());
});

it("opens an entry through the archive authority and cites the verified entry", async () => {
  const bytes = encode("notes in the archive\n");
  const server = serve({
    pages: { 0: { total: 1, items: [entry("notes/a+b & c.txt", bytes.length)] } },
    contents: { "notes/a+b & c.txt": bytes },
  });
  const writeText = vi.fn(async () => undefined);
  vi.stubGlobal("navigator", { clipboard: { writeText } });
  mount();
  await fireEvent.click(await screen.findByRole("button", { name: /notes\/a\+b & c\.txt/ }));
  expect(await screen.findByText("notes in the archive")).toBeTruthy();
  expect(server.prepared).toEqual([
    {
      node_id: 7,
      revision: 5,
      version_id: archiveVersion,
      blob_hash: archive.blobHash,
      size: archive.size,
      zip_entry: "notes/a+b & c.txt",
      purpose: "preview",
    },
  ]);
  const citation = screen.getByLabelText("Archive entry citation");
  expect(citation.textContent).toContain("notes/a+b & c.txt");
  expect(citation.textContent).toContain(archiveVersion);
  await waitFor(() => expect(citation.textContent).toContain(sha(bytes)));
  await fireEvent.click(screen.getByRole("button", { name: "Copy citation" }));
  await waitFor(() => expect(screen.getByText("Copied")).toBeTruthy());
  expect(writeText).toHaveBeenCalledWith(
    JSON.stringify({ version_id: archiveVersion, entry: "notes/a+b & c.txt", sha256: sha(bytes) }),
  );
});

it("shows the entry just opened, not the previous one, and drops its citation", async () => {
  const first = encode("first entry text");
  const second = encode("second entry text");
  serve({
    pages: {
      0: { total: 2, items: [entry("a.txt", first.length), entry("b.txt", second.length)] },
    },
    contents: { "a.txt": first, "b.txt": second },
  });
  mount();
  await fireEvent.click(await screen.findByRole("button", { name: /a\.txt/ }));
  await screen.findByText("first entry text");
  await waitFor(() => expect(screen.getByRole("button", { name: "Copy citation" })).toBeTruthy());
  await fireEvent.click(screen.getByRole("button", { name: "Back to archive" }));
  await fireEvent.click(await screen.findByRole("button", { name: /b\.txt/ }));
  await screen.findByText("second entry text");
  expect(screen.queryByText("first entry text")).toBeNull();
  const facts = screen.getByRole("region", { name: "Archive entry" }).textContent ?? "";
  expect(facts).toContain(sha(second));
  expect(facts).not.toContain(sha(first));
});

it("withholds the citation when the received bytes disagree with the entry hash", async () => {
  const bytes = encode("genuine entry");
  serve({
    pages: { 0: { total: 1, items: [entry("a.txt", bytes.length)] } },
    contents: { "a.txt": bytes },
    tamper: () => encode("forged entry!"),
  });
  mount();
  await fireEvent.click(await screen.findByRole("button", { name: /a\.txt/ }));
  expect(await screen.findByText(/disagreed with the selected document/)).toBeTruthy();
  expect(screen.queryByText("forged entry!")).toBeNull();
  expect(screen.getByText("Pending verification")).toBeTruthy();
  expect(
    (screen.getByRole("button", { name: "Copy citation" }) as HTMLButtonElement).disabled,
  ).toBe(true);
});

it("says how to read an entry the browser cannot preview", async () => {
  serve({
    pages: { 0: { total: 1, items: [entry("blob.bin", 4)] } },
    prepare: () =>
      problem(422, "preview_unsupported", "the selected version is not an eligible preview"),
  });
  mount();
  await fireEvent.click(await screen.findByRole("button", { name: /blob\.bin/ }));
  expect(await screen.findByText(/This entry has no browser preview/)).toBeTruthy();
  expect(screen.getByText(/HTTP API/)).toBeTruthy();
  expect(screen.getByText("Pending verification")).toBeTruthy();
});

it("starts over at the listing when another archive version is selected", async () => {
  const bytes = encode("old archive entry");
  serve({
    pages: { 0: { total: 1, items: [entry("a.txt", bytes.length)] } },
    contents: { "a.txt": bytes },
  });
  const view = mount();
  await fireEvent.click(await screen.findByRole("button", { name: /a\.txt/ }));
  await screen.findByText("old archive entry");
  await view.rerender({
    source: {
      ...archive,
      versionID: "22222222-2222-4222-8222-222222222222",
      key: `live:7:22222222-2222-4222-8222-222222222222:${"b".repeat(64)}:4096`,
    },
  });
  expect(screen.queryByText("old archive entry")).toBeNull();
  expect(screen.queryByRole("region", { name: "Archive entry" })).toBeNull();
  expect(await screen.findByRole("list", { name: "Archive entries" })).toBeTruthy();
});

it("replaces a shown entry when the preview is pointed at another entry of the same archive", async () => {
  const first = encode("first entry text");
  const second = encode("second entry text");
  serve({ contents: { "a.txt": first, "b.txt": second } });
  const verified = vi.fn();
  const view = render(OriginalPreview, {
    session: "session",
    source: archive,
    authorizationRevision: 5,
    onauthfailure: vi.fn(),
    entry: { path: "a.txt", size: first.length },
    onverified: verified,
  });
  await screen.findByText("first entry text");
  expect(verified).toHaveBeenLastCalledWith(sha(first));
  await view.rerender({ entry: { path: "b.txt", size: second.length } });
  await screen.findByText("second entry text");
  expect(screen.queryByText("first entry text")).toBeNull();
  expect(verified).toHaveBeenLastCalledWith(sha(second));
});
