import { readFileSync } from "node:fs";
import { render, fireEvent, screen, cleanup } from "@testing-library/svelte";
import { afterEach, expect, it, vi } from "vite-plus/test";
import RedactionReview from "./RedactionReview.svelte";
import type { RedactionMask, RedactionPreparation } from "./generated/docbank.js";
import type { SelectedSource } from "./selectedSource.js";

const preparationFixture = JSON.parse(
  readFileSync("../cmd/docbank/testdata/redaction-preparation.json", "utf8"),
) as RedactionPreparation;

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});
const source: SelectedSource = {
  kind: "live",
  key: "synthetic",
  nodeID: 3,
  mutationRevision: 1,
  versionID: "00000000-0000-4000-8000-000000000001",
  blobHash: "a".repeat(64),
  size: 1083,
  name: "synthetic.pdf",
  path: "/synthetic.pdf",
  mimeType: "application/pdf",
  modifiedAt: "2026-01-01T00:00:00Z",
};
it("Escape dismisses only the inner discard dialog, then closing aborts preparation", async () => {
  let signal: AbortSignal | undefined;
  vi.spyOn(globalThis, "fetch").mockImplementation((_url, init) => {
    if (init?.method === "DELETE") return Promise.resolve(new Response(null, { status: 204 }));
    return new Promise((_resolve, reject) => {
      const requestSignal = init?.signal as AbortSignal;
      if (String(_url).includes("/nodes/")) signal = requestSignal;
      requestSignal.addEventListener("abort", () => reject(signal?.reason), { once: true });
    });
  });
  const onclose = vi.fn();
  render(RedactionReview, {
    active: true,
    onworkspaceclose: vi.fn(),
    session: "synthetic-tab",
    source,
    authorizationRevision: 1,
    onclose,
    onauthfailure: vi.fn(),
  });
  await screen.findByText("Preparing PDF…");
  await fireEvent.click(screen.getByRole("button", { name: "Back to reading" }));
  const inner = await screen.findByRole("dialog", { name: "Discard redaction?" });
  await fireEvent.keyDown(inner, { key: "Escape" });
  expect(screen.queryByRole("dialog", { name: "Discard redaction?" })).toBeNull();
  expect(screen.getByText("Preparing PDF…")).toBeTruthy();
  expect(onclose).not.toHaveBeenCalled();
  expect(signal?.aborted).toBe(false);
  await fireEvent.click(screen.getByRole("button", { name: "Cancel preparation" }));
  expect(signal?.aborted).toBe(true);
  expect(onclose).toHaveBeenCalledOnce();
});

it("routes an expired session to the app and never presents an empty successful editor", async () => {
  vi.spyOn(globalThis, "fetch").mockResolvedValue(
    new Response(JSON.stringify({ title: "Session expired", status: 401, code: "unauthorized" }), {
      status: 401,
      headers: { "Content-Type": "application/problem+json" },
    }),
  );
  const onauthfailure = vi.fn();
  render(RedactionReview, {
    active: true,
    onworkspaceclose: vi.fn(),
    session: "synthetic-tab",
    source,
    authorizationRevision: 1,
    onclose: vi.fn(),
    onauthfailure,
  });
  await vi.waitFor(() => expect(onauthfailure).toHaveBeenCalledOnce());
  expect(screen.queryByRole("button", { name: "Preview redaction" })).toBeNull();
  expect(screen.queryByText("No masks")).toBeNull();
});

it("pagehide releases only the preview and closes the cached editor", async () => {
  let preparation: AbortSignal | undefined;
  const cleanupRequests: { path: string; session: string | null; keepalive?: boolean }[] = [];
  vi.spyOn(globalThis, "fetch").mockImplementation((url, init) => {
    if (init?.method === "DELETE") {
      cleanupRequests.push({
        path: String(url),
        session: new Headers(init.headers).get("X-Docbank-Web-Session"),
        keepalive: init.keepalive,
      });
      return Promise.resolve(new Response(null, { status: 204 }));
    }
    return new Promise((_resolve, reject) => {
      const requestSignal = init?.signal as AbortSignal;
      if (String(url).includes("/nodes/")) preparation = requestSignal;
      requestSignal.addEventListener("abort", () => reject(preparation?.reason), { once: true });
    });
  });
  const onclose = vi.fn();
  render(RedactionReview, {
    active: true,
    onworkspaceclose: onclose,
    session: "synthetic-tab",
    source,
    authorizationRevision: 1,
    onclose,
    onauthfailure: vi.fn(),
  });
  await screen.findByText("Preparing PDF…");
  await fireEvent(window, new PageTransitionEvent("pagehide", { persisted: true }));
  expect(preparation?.aborted).toBe(true);
  expect(cleanupRequests).toEqual([
    { path: "/api/v1/redaction/previews", session: "synthetic-tab", keepalive: true },
  ]);
  expect(onclose).toHaveBeenCalledOnce();
});

it("loads, saves, refuses mismatched files, and confirms before replacing masks", async () => {
  const fixtureSource: SelectedSource = {
    kind: "live",
    key: "fixture",
    nodeID: preparationFixture.selection.node_id,
    mutationRevision: preparationFixture.selection.revision,
    versionID: preparationFixture.selection.source.version_id,
    blobHash: preparationFixture.selection.source.sha256,
    size: preparationFixture.selection.source.size,
    name: "synthetic.pdf",
    path: "/synthetic.pdf",
    mimeType: "application/pdf",
    modifiedAt: "2026-01-01T00:00:00Z",
  };
  vi.spyOn(globalThis, "fetch").mockImplementation((url, init) => {
    const path = String(url);
    if (init?.method === "DELETE") return Promise.resolve(new Response(null, { status: 204 }));
    if (path.includes(`/nodes/${fixtureSource.nodeID}`))
      return Promise.resolve(
        new Response(
          JSON.stringify({
            id: fixtureSource.nodeID,
            kind: "file",
            name: fixtureSource.name,
            revision: fixtureSource.mutationRevision,
            current_version_id: fixtureSource.versionID,
            blob_hash: fixtureSource.blobHash,
            size: fixtureSource.size,
          }),
          { status: 200, headers: { "Content-Type": "application/json" } },
        ),
      );
    if (path.endsWith("/api/v1/redaction/prepare"))
      return Promise.resolve(
        new Response(JSON.stringify(preparationFixture), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        }),
      );
    return new Promise((_resolve, reject) => {
      const signal = init?.signal as AbortSignal | undefined;
      signal?.addEventListener("abort", () => reject(signal.reason), { once: true });
    });
  });

  const savedBlobs: Blob[] = [];
  const downloads: { href: string; download: string }[] = [];
  vi.spyOn(URL, "createObjectURL").mockImplementation((blob) => {
    savedBlobs.push(blob as Blob);
    return `blob:test-${savedBlobs.length}`;
  });
  vi.spyOn(URL, "revokeObjectURL").mockImplementation(() => undefined);
  vi.spyOn(HTMLAnchorElement.prototype, "click").mockImplementation(function (
    this: HTMLAnchorElement,
  ) {
    downloads.push({ href: this.href, download: this.download });
  });

  render(RedactionReview, {
    active: true,
    onworkspaceclose: vi.fn(),
    session: "synthetic-tab",
    source: fixtureSource,
    authorizationRevision: fixtureSource.mutationRevision,
    onclose: vi.fn(),
    onauthfailure: vi.fn(),
  });

  const loadButton = await screen.findByRole("button", { name: "Load JSON" });
  const saveButton = screen.getByRole("button", { name: "Save JSON" }) as HTMLButtonElement;
  expect(loadButton).toBeTruthy();
  expect(saveButton.disabled).toBe(true);
  const input = screen.getByLabelText("Load mask JSON") as HTMLInputElement;

  const box = preparationFixture.map.atoms[0]!.boxes[0]!;
  const firstSet: RedactionMask[] = [
    {
      id: "11111111-1111-4111-8111-111111111111",
      selector: {
        kind: "text",
        map_sha256: preparationFixture.map.sha256,
        span: { start: 0, end: 6 },
      },
    },
    {
      id: "22222222-2222-4222-8222-222222222222",
      selector: {
        kind: "rectangle",
        map_sha256: preparationFixture.map.sha256,
        boxes: [box],
      },
    },
  ];
  const makeFile = (value: unknown, name = "masks.json") =>
    new File([JSON.stringify(value)], name, { type: "application/json" });

  await fireEvent.change(input, { target: { files: [makeFile(firstSet)] } });
  await screen.findByText("Text · Page 1");
  expect(screen.getByText("Rectangle 2 · Page 1")).toBeTruthy();
  expect(saveButton.disabled).toBe(false);
  expect(
    (screen.getByRole("button", { name: "Preview redaction" }) as HTMLButtonElement).disabled,
  ).toBe(false);

  // Save JSON works directly while editing, before any preview exists.
  await fireEvent.click(saveButton);
  expect(downloads).toHaveLength(1);
  expect(downloads[0]!.download).toBe("synthetic-PRIVATE-masks.json");
  expect(JSON.parse(await savedBlobs[0]!.text())).toEqual(firstSet);

  // Mismatched map_sha256 fails fast without prompting or altering current masks.
  const wrongPDF: RedactionMask[] = [
    {
      id: "33333333-3333-4333-8333-333333333333",
      selector: { kind: "page", map_sha256: "0".repeat(64), pages: [1] },
    },
  ];
  await fireEvent.change(input, { target: { files: [makeFile(wrongPDF, "other.json")] } });
  await screen.findByRole("alert");
  expect(screen.getByRole("alert").textContent).toContain("different PDF or version");
  expect(screen.queryByRole("dialog", { name: "Replace current masks?" })).toBeNull();
  expect(screen.getByText("Text · Page 1")).toBeTruthy();

  // Loading another valid file over existing masks asks for confirmation first.
  const replacement: RedactionMask[] = [
    {
      id: "44444444-4444-4444-8444-444444444444",
      selector: { kind: "page", map_sha256: preparationFixture.map.sha256, pages: [1] },
    },
  ];
  await fireEvent.change(input, { target: { files: [makeFile(replacement, "page-mask.json")] } });
  const confirm = await screen.findByRole("dialog", { name: "Replace current masks?" });
  await fireEvent.click(screen.getByRole("button", { name: "Keep current" }));
  expect(screen.queryByRole("dialog", { name: "Replace current masks?" })).toBeNull();
  expect(screen.getByText("Text · Page 1")).toBeTruthy();
  expect(screen.queryByText("Whole page 1")).toBeNull();

  // Confirming replaces current masks cleanly.
  await fireEvent.change(input, { target: { files: [makeFile(replacement, "page-mask.json")] } });
  expect(confirm).toBeTruthy();
  await screen.findByRole("dialog", { name: "Replace current masks?" });
  await fireEvent.click(screen.getByRole("button", { name: "Replace masks" }));
  await screen.findByText("Whole page 1");
  expect(screen.queryByText("Text · Page 1")).toBeNull();
});
