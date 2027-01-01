import { createHash } from "node:crypto";
import { afterEach, expect, it, vi } from "vite-plus/test";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/svelte";
import VerifiedPreview from "./VerifiedPreview.svelte";
import OriginalPreview from "./OriginalPreview.svelte";
import type { SelectedSource } from "./selectedSource.js";

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

function source(content: Uint8Array, versionID: string, mimeType = "text/plain"): SelectedSource {
  const blobHash = createHash("sha256").update(content).digest("hex");
  return {
    kind: "snapshot",
    key: `snapshot:7:${versionID}:${blobHash}:${content.length}`,
    nodeID: 7,
    mutationRevision: 3,
    versionID,
    blobHash,
    size: content.length,
    name: mimeType.startsWith("image/") ? "scan.png" : "report.txt",
    path: mimeType.startsWith("image/") ? "/scan.png" : "/report.txt",
    mimeType,
    modifiedAt: "2026-09-10T12:00:00Z",
    observedAt: "2026-09-11T12:00:00Z",
    originalTags: [],
    collectionIDs: [],
  };
}

function ready(selected: SelectedSource, ticket: string): Response {
  return new Response(
    `${JSON.stringify({
      phase: "ready",
      received: selected.size,
      total: selected.size,
      url: `/api/daemon/web-download/file?ticket=${ticket}`,
      name: selected.name,
      version_id: selected.versionID,
      blob_hash: selected.blobHash,
    })}\n`,
  );
}

function body(selected: SelectedSource, bytes: Uint8Array): Response {
  return new Response(Uint8Array.from(bytes).buffer, {
    headers: {
      "Content-Type": selected.mimeType,
      "Content-Length": String(bytes.length),
      "Content-Digest": `sha-256=:${createHash("sha256").update(bytes).digest("base64")}:`,
      "X-Docbank-Content-Version": selected.versionID,
      "X-Docbank-Blob-Hash": selected.blobHash,
      "X-Docbank-Blob-Size": String(selected.size),
    },
  });
}

it("retries a stale original when authorization advances and keeps verified content", async () => {
  const bytes = new TextEncoder().encode("Unchanged document after a metadata edit");
  const selected = source(bytes, "11111111-1111-4111-8111-111111111111");
  const revisions: number[] = [];
  let downloads = 0;
  vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init) => {
    if (init?.method === "POST") {
      const { revision } = JSON.parse(String(init.body));
      revisions.push(revision);
      if (revision === 8)
        return Response.json(
          { status: 409, code: "download_selection_stale", detail: "Selection is stale" },
          { status: 409, headers: { "Content-Type": "application/problem+json" } },
        );
      if (revision === 9) return ready(selected, "refreshed");
    }
    if (String(input).endsWith("ticket=refreshed")) {
      downloads++;
      return body(selected, bytes);
    }
    throw new Error(`Unexpected request ${String(input)}`);
  });
  const view = render(OriginalPreview, {
    session: "session",
    source: selected,
    authorizationRevision: 8,
    onauthfailure: vi.fn(),
  });
  await screen.findByText("Selection is stale");
  await view.rerender({ authorizationRevision: 9 });
  const content = await screen.findByText("Unchanged document after a metadata edit");
  expect(revisions).toEqual([8, 9]);
  await view.rerender({ authorizationRevision: 10 });
  expect(screen.getByText("Unchanged document after a metadata edit")).toBe(content);
  expect(revisions).toEqual([8, 9]);
  expect(downloads).toBe(1);
});

it("keeps Email available and selected for a parameterized email MIME type", async () => {
  const selected = source(
    new TextEncoder().encode("Subject: Synthetic\r\n\r\nBody"),
    "11111111-1111-4111-8111-111111111111",
    "MESSAGE/RFC822\t; charset=utf-8",
  );
  vi.spyOn(globalThis, "fetch").mockResolvedValue(
    Response.json({ state: "pending" }, { status: 202 }),
  );
  render(VerifiedPreview, {
    session: "session",
    source: selected,
    authorizationRevision: 8,
    activeTab: "email",
    onauthfailure: vi.fn(),
  });
  expect(screen.getByRole("tab", { name: "Email" }).getAttribute("aria-selected")).toBe("true");
  expect(await screen.findByText(/Email decoding is pending/)).toBeTruthy();
});

it("falls back to verified Preview when an Email tab survives non-email selection", async () => {
  const bytes = new TextEncoder().encode("Selected ordinary document");
  const selected = source(bytes, "11111111-1111-4111-8111-111111111111");
  vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init) => {
    if (init?.method === "POST") return ready(selected, "ordinary");
    if (String(input).endsWith("ticket=ordinary")) return body(selected, bytes);
    throw new Error(`Unexpected request ${String(input)}`);
  });
  render(VerifiedPreview, {
    session: "session",
    source: selected,
    authorizationRevision: 8,
    activeTab: "email",
    onauthfailure: vi.fn(),
  });
  expect(await screen.findByText("Selected ordinary document")).toBeTruthy();
  expect(screen.getByRole("tab", { name: "Preview" }).getAttribute("aria-selected")).toBe("true");
  expect(screen.queryByRole("tab", { name: "Email" })).toBeNull();
});

it("shows only the newly selected exact version when source and session change", async () => {
  const oldBytes = new TextEncoder().encode("old frozen text");
  const newBytes = new TextEncoder().encode("new selected text");
  const oldSource = source(oldBytes, "11111111-1111-4111-8111-111111111111");
  const newSource = source(newBytes, "22222222-2222-4222-8222-222222222222");
  let oldBodySignal: AbortSignal | undefined;
  vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init) => {
    const path = String(input);
    if (init?.method === "POST") {
      const request = JSON.parse(String(init.body)) as { version_id: string };
      return request.version_id === oldSource.versionID
        ? ready(oldSource, "old")
        : ready(newSource, "new");
    }
    if (path.endsWith("ticket=old") && init?.method !== "DELETE") {
      oldBodySignal = init?.signal ?? undefined;
      return new Promise<Response>((_resolve, reject) => {
        init?.signal?.addEventListener("abort", () =>
          reject(new DOMException("cancelled", "AbortError")),
        );
      });
    }
    if (path.endsWith("ticket=new")) return body(newSource, newBytes);
    if (init?.method === "DELETE") return new Response(null, { status: 204 });
    throw new Error(`unexpected request ${path}`);
  });
  const view = render(VerifiedPreview, {
    session: "first-session",
    source: oldSource,
    authorizationRevision: 8,
    onauthfailure: vi.fn(),
  });
  await waitFor(() => expect(oldBodySignal).toBeTruthy());

  await view.rerender({
    session: "second-session",
    source: newSource,
    authorizationRevision: 9,
    onauthfailure: vi.fn(),
  });

  expect(await screen.findByText("new selected text")).toBeTruthy();
  expect(oldBodySignal?.aborted).toBe(true);
  expect(screen.queryByText("old frozen text")).toBeNull();
});

it.each([
  ["image/jpeg", false],
  ["image/png", false],
  ["image/png", true],
] as const)(
  "previews %s without page frames (runtime %s) and revokes its URL",
  async (mimeType, runtime) => {
    const bytes = new Uint8Array([137, 80, 78, 71]);
    const selected = source(bytes, "33333333-3333-4333-8333-333333333333", mimeType);
    const fetcher = vi.spyOn(globalThis, "fetch");
    if (mimeType === "image/png")
      fetcher.mockResolvedValueOnce(
        new Response(
          JSON.stringify({
            runtime_available: runtime,
            inventory: {
              source: {
                version_id: selected.versionID,
                sha256: selected.blobHash,
                size: selected.size,
              },
              page_count: 0,
              frames: [],
              recipes: [],
              images: [],
            },
          }),
        ),
      );
    fetcher
      .mockResolvedValueOnce(ready(selected, "image"))
      .mockResolvedValueOnce(body(selected, bytes));
    const createObjectURL = vi.fn(() => "blob:verified-image");
    const revokeObjectURL = vi.fn();
    Object.defineProperty(URL, "createObjectURL", {
      configurable: true,
      value: createObjectURL,
    });
    Object.defineProperty(URL, "revokeObjectURL", {
      configurable: true,
      value: revokeObjectURL,
    });

    const view = render(VerifiedPreview, {
      session: "session",
      source: selected,
      authorizationRevision: 8,
      onauthfailure: vi.fn(),
    });
    expect(
      (await screen.findByRole("img", { name: "Verified preview of scan.png" })).getAttribute(
        "src",
      ),
    ).toBe("blob:verified-image");
    expect(createObjectURL).toHaveBeenCalledOnce();

    view.unmount();
    expect(revokeObjectURL).toHaveBeenCalledWith("blob:verified-image");
  },
);

it("keeps unsupported content on the verified-download fallback without a preview request", async () => {
  const selected = source(
    new TextEncoder().encode("<svg/>"),
    "44444444-4444-4444-8444-444444444444",
    "image/svg+xml",
  );
  const fetchMock = vi.spyOn(globalThis, "fetch");

  render(VerifiedPreview, {
    session: "session",
    source: selected,
    authorizationRevision: 8,
    onauthfailure: vi.fn(),
  });

  expect(await screen.findByText(/This file has no preview/i)).toBeTruthy();
  expect(screen.getByRole("button", { name: "Download" })).toBeTruthy();
  expect(fetchMock).not.toHaveBeenCalled();
});

it("loads one exact rendition only while Text is active and keeps hostile markup inert", async () => {
  const original = new TextEncoder().encode("%PDF synthetic");
  const selected = source(original, "55555555-5555-4555-8555-555555555555", "application/pdf");
  const markdown = "Alpha 😀 <script>alert('blocked')</script> alpha";
  const envelope = {
    docbank: {
      contract: "docbank-sanitized-markdown/v1",
      source: { sha256: selected.blobHash, format: "pdf", media_type: selected.mimeType },
      rendition: {
        build_id: "e".repeat(64),
        rendition_request_fingerprint: "a".repeat(64),
        evidence_lexical_fingerprint: "b".repeat(64),
        normalized_evidence_contract: "normalized-evidence/v1",
        body_sha256: createHash("sha256").update(markdown).digest("hex"),
        completeness: "complete",
        truncated: false,
      },
      document: { unit_kind: "page", unit_count: 1 },
      navigation: {
        offset_base: "body",
        complete: true,
        entries: [{ key: "page:1", kind: "page", line: 1, byte: 0 }],
      },
    },
  };
  const text = new TextEncoder().encode(`---\n${JSON.stringify(envelope)}\n---\n${markdown}`);
  const digest = createHash("sha256").update(text).digest("hex");
  const authority = {
    profile: "b".repeat(64),
    generation: "c".repeat(64),
    attachment: "d".repeat(64),
    build: "e".repeat(64),
    artifact: `artifact_${"f".repeat(64)}`,
  };
  const fetchMock = vi.spyOn(globalThis, "fetch").mockImplementation(async (input) => {
    const path = String(input);
    if (path.endsWith("/pages/inventory")) return new Promise<Response>(() => {});
    if (path.endsWith("/api/v1/renditions/text"))
      return new Response(
        JSON.stringify({
          state: "ready",
          source: {
            node_id: selected.nodeID,
            revision: 8,
            version_id: selected.versionID,
            blob_hash: selected.blobHash,
            size: selected.size,
            media_type: selected.mimeType,
          },
          profile: { name: "archive", configuration: "configured", fingerprint: authority.profile },
          generation_id: authority.generation,
          attachment_id: authority.attachment,
          build_id: authority.build,
          artifact: {
            id: authority.artifact,
            sha256: digest,
            size: text.length,
            media_type: "text/markdown; charset=utf-8",
          },
        }),
        { headers: { "Content-Type": "application/json" } },
      );
    if (path.includes("/api/v1/renditions/text/content?"))
      return new Response(text, {
        headers: {
          "Content-Type": "text/markdown; charset=utf-8",
          "Content-Length": String(text.length),
          "Content-Digest": `sha-256=:${createHash("sha256").update(text).digest("base64")}:`,
          "X-Docbank-Rendition-SHA256": digest,
          "X-Docbank-Rendition-Size": String(text.length),
          "X-Docbank-Rendition-Profile": authority.profile,
          "X-Docbank-Rendition-Generation": authority.generation,
          "X-Docbank-Rendition-Attachment": authority.attachment,
          "X-Docbank-Rendition-Build": authority.build,
          "X-Docbank-Rendition-Artifact": authority.artifact,
        },
      });
    throw new Error(`unexpected request ${path}`);
  });
  const props = {
    session: "session",
    source: selected,
    authorizationRevision: 8,
    profileName: "archive",
    observed: {
      configuration: "configured" as const,
      profileFingerprint: authority.profile,
      generationID: authority.generation,
      coverageState: "complete" as const,
      attachmentID: authority.attachment,
      buildID: authority.build,
    },
    queryTerms: ["alpha"],
    highlightSets: [
      { id: "review-terms", name: "Review terms", terms: [{ text: "beta", color: "#ffcc00" }] },
    ],
    onauthfailure: vi.fn(),
  };
  const view = render(VerifiedPreview, props);
  await screen.findByText(/Verifying page…/);
  expect(fetchMock).toHaveBeenCalledTimes(1);
  await fireEvent.click(screen.getByRole("tab", { name: "Text" }));
  expect(await screen.findByText(/<script>alert\('blocked'\)<\/script>/)).toBeTruthy();
  expect(document.querySelector("script")).toBeNull();
  expect(document.querySelectorAll("mark[data-source='query']")).toHaveLength(2);
  expect(fetchMock).toHaveBeenCalledTimes(3);
  await view.rerender({ ...props, queryTerms: ["alpha", "blocked"] });
  await waitFor(() => expect(document.querySelectorAll("mark")).toHaveLength(3));
  expect(fetchMock).toHaveBeenCalledTimes(3);
});

it.each([
  ["rendition_text_too_large", "text"],
  ["unprocessed", "text"],
  ["unconfigured", "text"],
  ["unprocessed", "preview"],
  ["unconfigured", "preview"],
] as const)("keeps verified original text with Find for %s on %s", async (state, tab) => {
  const bytes = new TextEncoder().encode("Synthetic fallback evidence");
  const selected = source(bytes, "66666666-6666-4666-8666-666666666666");
  vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init) => {
    const path = String(input);
    if (path === "/api/v1/renditions/text" && state === "rendition_text_too_large")
      return Response.json(
        { code: state, detail: "Text exceeds the browser limit." },
        { status: 413 },
      );
    if (path === "/api/v1/renditions/text")
      return new Response(
        JSON.stringify({
          state,
          source: {
            node_id: selected.nodeID,
            revision: 8,
            version_id: selected.versionID,
            blob_hash: selected.blobHash,
            size: selected.size,
            media_type: selected.mimeType,
          },
          profile: {
            name: "",
            configuration: state === "unconfigured" ? "unconfigured" : "configured",
            fingerprint: state === "unconfigured" ? "" : "b".repeat(64),
          },
          generation_id: "",
          attachment_id: "",
          build_id: "",
        }),
        { headers: { "Content-Type": "application/json" } },
      );
    if (init?.method === "POST") return ready(selected, "fallback");
    if (path.endsWith("ticket=fallback")) return body(selected, bytes);
    throw new Error(`unexpected request ${path}`);
  });
  render(VerifiedPreview, {
    session: "session",
    source: selected,
    authorizationRevision: 8,
    activeTab: tab,
    searchContext: tab === "preview",
    queryTerms: ["fallback"],
    onauthfailure: vi.fn(),
  });
  const text = await screen.findByLabelText("Verified text of report.txt");
  await waitFor(() => expect(text.textContent).toBe("Synthetic fallback evidence"));
  expect(
    screen
      .getByRole("tab", { name: tab === "preview" ? "Preview" : "Text" })
      .getAttribute("aria-selected"),
  ).toBe("true");
  if (tab === "preview") {
    expect(screen.queryByRole("button", { name: "Original" })).toBeNull();
    expect(screen.queryByRole("button", { name: "Next match" })).toBeNull();
    expect(screen.getByText("1 match")).toBeTruthy();
    await fireEvent.click(screen.getByRole("button", { name: "Find in document" }));
  }
  expect(screen.getByRole("textbox", { name: "Find in verified text" })).toBeTruthy();
});

it.each([
  ["explicit reader", "text/plain", { profileName: "archive" }],
  [
    "pinned reading",
    "text/plain",
    {
      observed: {
        configuration: "configured",
        buildID: "a".repeat(64),
        attachmentID: "b".repeat(64),
      },
    },
  ],
  ["non-text original", "application/msword", {}],
] as const)("keeps the rendition size error for a %s", async (_, mimeType, props) => {
  const selected = source(new Uint8Array([65]), "66666666-6666-4666-8666-666666666666", mimeType);
  const fetcher = vi
    .spyOn(globalThis, "fetch")
    .mockResolvedValueOnce(
      Response.json(
        { code: "rendition_text_too_large", detail: "Text exceeds the browser limit." },
        { status: 413 },
      ),
    );
  render(VerifiedPreview, {
    session: "session",
    source: selected,
    authorizationRevision: 8,
    activeTab: "text",
    onauthfailure: vi.fn(),
    ...props,
  });
  expect(await screen.findByText("Text exceeds the browser limit.")).toBeTruthy();
  expect(fetcher).toHaveBeenCalledOnce();
});

it.each([0, 64 * 1024 * 1024 + 1])(
  "offers download without requesting preview bytes for a %i-byte PDF",
  async (size) => {
    const selected = {
      ...source(new Uint8Array([1]), "33333333-3333-4333-8333-333333333333", "application/pdf"),
      size,
    };
    const fetcher = vi.spyOn(globalThis, "fetch");
    render(VerifiedPreview, {
      session: "session",
      source: selected,
      authorizationRevision: 8,
      onauthfailure: vi.fn(),
    });
    await screen.findByText(/Download the verified original|use verified download instead/);
    expect(screen.queryByRole("button", { name: /Refresh|Render/ })).toBeNull();
    expect(fetcher).not.toHaveBeenCalled();
  },
);

it("opens an email on its Email tab and offers no Preview it cannot render", async () => {
  const selected = source(
    new TextEncoder().encode("From: a@example.com\r\n\r\nhello"),
    "66666666-6666-4666-8666-666666666666",
    "message/rfc822",
  );
  vi.spyOn(globalThis, "fetch").mockImplementation(() => new Promise(() => {}));

  render(VerifiedPreview, {
    session: "session",
    source: selected,
    authorizationRevision: 8,
    onauthfailure: vi.fn(),
  });

  expect(screen.queryByRole("tab", { name: "Preview" })).toBeNull();
  expect(screen.getByRole("tab", { name: "Email" }).getAttribute("aria-selected")).toBe("true");
});

it("keeps completed tabs mounted and loads an unvisited tab only when opened", async () => {
  const bytes = new TextEncoder().encode("Already verified document");
  const selected = source(bytes, "11111111-1111-4111-8111-111111111111");
  const fetcher = vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init) => {
    if (String(input) === "/api/v1/renditions/text")
      return Response.json({
        state: "unprocessed",
        source: {
          node_id: selected.nodeID,
          revision: 8,
          version_id: selected.versionID,
          blob_hash: selected.blobHash,
          size: selected.size,
          media_type: selected.mimeType,
        },
        profile: { name: "", configuration: "configured", fingerprint: "b".repeat(64) },
        generation_id: "",
        attachment_id: "",
        build_id: "",
      });
    if (init?.method === "POST") return ready(selected, "cached-preview");
    if (String(input).endsWith("ticket=cached-preview")) return body(selected, bytes);
    if (String(input).includes("duplicates")) return Response.json({}, { status: 404 });
    throw new Error(`Unexpected request ${String(input)}`);
  });
  render(VerifiedPreview, {
    session: "session",
    source: selected,
    authorizationRevision: 8,
    onauthfailure: vi.fn(),
  });
  const preview = await screen.findByText("Already verified document");
  expect(fetcher.mock.calls.filter(([input]) => String(input).includes("duplicates"))).toHaveLength(
    0,
  );
  await fireEvent.click(screen.getByRole("tab", { name: "Duplicates" }));
  await screen.findByText("No duplicates");
  await fireEvent.click(screen.getByRole("tab", { name: "Text" }));
  const find = await screen.findByRole("textbox", { name: "Find in verified text" });
  await fireEvent.input(find, { target: { value: "verified" } });
  await fireEvent.click(screen.getByRole("tab", { name: "Duplicates" }));
  const completedRequests = fetcher.mock.calls.filter(
    ([input]) => String(input) !== "/api/v1/renditions/text",
  ).length;
  await fireEvent.click(screen.getByRole("tab", { name: "Text" }));
  expect(screen.queryByText("Loading text…")).toBeNull();
  expect(screen.getByRole("textbox", { name: "Find in verified text" })).toBe(find);
  expect((find as HTMLInputElement).value).toBe("verified");
  await fireEvent.click(screen.getByRole("tab", { name: "Preview" }));
  expect(screen.getByText("Already verified document")).toBe(preview);
  await fireEvent.click(screen.getByRole("tab", { name: "Duplicates" }));
  expect(screen.getByText("No duplicates")).toBeTruthy();
  expect(
    fetcher.mock.calls.filter(([input]) => String(input) !== "/api/v1/renditions/text"),
  ).toHaveLength(completedRequests);
});

it("lists a stored ZIP's entries in Preview instead of offering no preview", async () => {
  const selected = source(
    new Uint8Array(64),
    "11111111-1111-4111-8111-111111111111",
    "application/zip",
  );
  const fetcher = vi.spyOn(globalThis, "fetch").mockImplementation(async (input) => {
    if (String(input).includes("/zip-entries?"))
      return Response.json({
        items: [
          {
            path: "notes/a.txt",
            size: 5,
            modified: "2026-09-10T12:00:00Z",
            directory: false,
            encrypted: false,
            unsupported: false,
            ambiguous: false,
          },
        ],
        total: 1,
        limit: 100,
        offset: 0,
      });
    throw new Error(`Unexpected request ${String(input)}`);
  });
  render(VerifiedPreview, {
    session: "session",
    source: selected,
    authorizationRevision: 8,
    onauthfailure: vi.fn(),
  });
  expect(await screen.findByRole("button", { name: /notes\/a\.txt/ })).toBeTruthy();
  expect(screen.queryByText(/has no preview/)).toBeNull();
  expect(fetcher.mock.calls.some(([, init]) => init?.method === "POST")).toBe(false);
});
