import { createHash } from "node:crypto";
import { afterEach, describe, expect, it, vi } from "vite-plus/test";
import {
  cancelPreparedDownload,
  prepareCurrentDownload,
  prepareExactDownload,
  prepareVersionDownload,
  readVerifiedPreview,
} from "./download.js";
import type { ContentVersion, Node } from "./generated/docbank.js";
import type { SelectedSource } from "./selectedSource.js";

const node: Node = {
  id: 7,
  parent_id: 2,
  name: "quarterly-report.txt",
  kind: "file",
  current_version_id: "12345678-1234-4123-8123-123456789abc",
  blob_hash: "a".repeat(64),
  size: 25,
  mime_type: "text/plain",
  revision: 3,
  created_at: "2026-07-26T12:00:00Z",
  modified_at: "2026-07-26T12:00:00Z",
};

const retainedVersion: ContentVersion = {
  id: "abcdefab-cdef-4abc-8def-abcdefabcdef",
  node_id: node.id,
  blob_hash: "b".repeat(64),
  size: 12,
  mime_type: "text/plain",
  recorded_at: "2026-07-20T12:00:00Z",
  node_revision: 1,
  introduced_operation_id: "87654321-4321-4321-8321-cba987654321",
  transition_kind: "content_create",
};

afterEach(() => {
  vi.unstubAllGlobals();
});

describe("prepareCurrentDownload", () => {
  it("accepts monotonic progress and exact terminal authority", async () => {
    const events = [
      JSON.stringify({ phase: "progress", total: 25 }),
      JSON.stringify({ phase: "progress", received: 12, total: 25 }),
      JSON.stringify({
        phase: "ready",
        received: 25,
        total: 25,
        url: "/api/daemon/web-download/file?ticket=one-use",
        name: node.name,
        version_id: node.current_version_id,
        blob_hash: node.blob_hash,
      }),
    ].join("\n");
    vi.stubGlobal(
      "fetch",
      vi.fn().mockResolvedValue(
        new Response(events + "\n", {
          status: 200,
          headers: { "Content-Type": "application/x-ndjson" },
        }),
      ),
    );
    const progress: number[] = [];

    const prepared = await prepareCurrentDownload(
      "browser-session",
      node,
      new AbortController().signal,
      (value) => progress.push(value.received),
    );

    expect(prepared).toEqual({
      url: "/api/daemon/web-download/file?ticket=one-use",
      name: node.name,
      versionID: node.current_version_id,
      blobHash: node.blob_hash,
      size: node.size,
    });
    expect(progress).toEqual([0, 12, 25]);
    const [path, init] = vi.mocked(fetch).mock.calls[0];
    expect(path).toBe("/api/daemon/web-download");
    expect(init?.method).toBe("POST");
    expect(new Headers(init?.headers).get("X-Docbank-Web-Session")).toBe("browser-session");
  });

  it("rejects a ready event that names different content", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn().mockResolvedValue(
        new Response(
          `${JSON.stringify({
            phase: "ready",
            received: 25,
            total: 25,
            url: "/api/daemon/web-download/file?ticket=one-use",
            name: node.name,
            version_id: node.current_version_id,
            blob_hash: "b".repeat(64),
          })}\n`,
          { status: 200 },
        ),
      ),
    );

    await expect(
      prepareCurrentDownload(
        "browser-session",
        node,
        new AbortController().signal,
        () => undefined,
      ),
    ).rejects.toThrow("disagreed with the selected document");
  });

  it("binds a retained-version request and receipt to immutable authority", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn().mockResolvedValue(
        new Response(
          [
            JSON.stringify({ phase: "progress", total: retainedVersion.size }),
            JSON.stringify({
              phase: "ready",
              received: retainedVersion.size,
              total: retainedVersion.size,
              url: "/api/daemon/web-download/file?ticket=historical",
              name: node.name,
              version_id: retainedVersion.id,
              blob_hash: retainedVersion.blob_hash,
            }),
            "",
          ].join("\n"),
          { status: 200 },
        ),
      ),
    );

    const prepared = await prepareVersionDownload(
      "browser-session",
      node,
      retainedVersion,
      new AbortController().signal,
      () => undefined,
    );

    expect(prepared.versionID).toBe(retainedVersion.id);
    expect(prepared.blobHash).toBe(retainedVersion.blob_hash);
    const [, init] = vi.mocked(fetch).mock.calls[0];
    expect(JSON.parse(String(init?.body))).toEqual({
      node_id: node.id,
      revision: node.revision,
      version_id: retainedVersion.id,
      blob_hash: retainedVersion.blob_hash,
      size: retainedVersion.size,
    });
  });
});

describe("exact selected-source preview", () => {
  const content = new TextEncoder().encode("historical selected bytes\n");
  const hash = createHash("sha256").update(content).digest("hex");
  const digest = createHash("sha256").update(content).digest("base64");
  const source: SelectedSource = {
    kind: "snapshot",
    key: `snapshot:7:${retainedVersion.id}:${hash}:${content.length}`,
    nodeID: 7,
    mutationRevision: 3,
    versionID: retainedVersion.id,
    blobHash: hash,
    size: content.length,
    name: "historical.txt",
    path: "/records/historical.txt",
    mimeType: "text/plain; charset=utf-8",
    modifiedAt: "2026-07-20T12:00:00Z",
    observedAt: "2026-07-21T12:00:00Z",
    originalTags: [],
    collectionIDs: [],
  };

  function ready(ticket = "preview", name = source.name): Response {
    return new Response(
      `${JSON.stringify({
        phase: "ready",
        received: source.size,
        total: source.size,
        url: `/api/daemon/web-download/file?ticket=${ticket}`,
        name,
        version_id: source.versionID,
        blob_hash: source.blobHash,
      })}\n`,
      { status: 200 },
    );
  }

  function body(overrides: Record<string, string> = {}, bytes = content): Response {
    return new Response(bytes, {
      status: 200,
      headers: {
        "Content-Type": source.mimeType,
        "Content-Length": String(bytes.length),
        "Content-Digest": `sha-256=:${digest}:`,
        "X-Docbank-Content-Version": source.versionID,
        "X-Docbank-Blob-Hash": source.blobHash,
        "X-Docbank-Blob-Size": String(source.size),
        ...overrides,
      },
    });
  }

  it("uses a live revision only as authorization for the pinned historical bytes", async () => {
    vi.stubGlobal("fetch", vi.fn().mockResolvedValue(ready()));

    const prepared = await prepareExactDownload(
      "browser-session",
      source,
      11,
      "preview",
      new AbortController().signal,
      () => undefined,
    );

    expect(prepared.versionID).toBe(source.versionID);
    const [, init] = vi.mocked(fetch).mock.calls[0];
    expect(JSON.parse(String(init?.body))).toEqual({
      node_id: 7,
      revision: 11,
      version_id: source.versionID,
      blob_hash: source.blobHash,
      size: source.size,
      purpose: "preview",
    });
  });

  it("publishes verified PDF bytes as a local viewer URL", async () => {
    const create = vi.spyOn(URL, "createObjectURL").mockReturnValue("blob:verified-pdf");
    vi.stubGlobal(
      "fetch",
      vi
        .fn()
        .mockResolvedValueOnce(ready())
        .mockResolvedValueOnce(body({ "Content-Type": "application/pdf" })),
    );
    const preview = await readVerifiedPreview(
      "browser-session",
      { ...source, mimeType: "application/pdf" },
      11,
      new AbortController().signal,
      () => undefined,
    );
    expect(preview).toEqual({
      kind: "pdf",
      url: "blob:verified-pdf",
      mediaType: "application/pdf",
    });
    expect(create.mock.calls[0]![0]).toBeInstanceOf(Blob);
    const blob = create.mock.calls[0]![0] as Blob;
    expect(blob.type).toBe("application/pdf");
    expect(blob.size).toBe(content.length);
  });

  it("accepts the daemon's current safe filename without changing pinned bytes", async () => {
    vi.stubGlobal("fetch", vi.fn().mockResolvedValue(ready("renamed", "renamed-live.txt")));

    const prepared = await prepareExactDownload(
      "browser-session",
      source,
      11,
      "native",
      new AbortController().signal,
      () => undefined,
    );

    expect(prepared.name).toBe("renamed-live.txt");
    expect(prepared.versionID).toBe(source.versionID);
    expect(prepared.blobHash).toBe(source.blobHash);
  });

  it("cancels a ready ticket when cancellation or stream failure wins before return", async () => {
    const controller = new AbortController();
    vi.stubGlobal(
      "fetch",
      vi
        .fn()
        .mockResolvedValueOnce(ready("resolved-before-cancel"))
        .mockResolvedValueOnce(new Response(null, { status: 204 })),
    );

    await expect(
      prepareExactDownload("browser-session", source, 11, "native", controller.signal, () =>
        controller.abort(),
      ),
    ).rejects.toMatchObject({ name: "AbortError" });
    expect(vi.mocked(fetch).mock.calls[1]?.[0]).toBe(
      "/api/daemon/web-download?ticket=resolved-before-cancel",
    );

    const continued = new Response(
      `${await ready("resolved-before-failure").text()}${JSON.stringify({ phase: "unknown" })}\n`,
    );
    vi.stubGlobal(
      "fetch",
      vi
        .fn()
        .mockResolvedValueOnce(continued)
        .mockResolvedValueOnce(new Response(null, { status: 204 })),
    );
    await expect(
      prepareExactDownload(
        "browser-session",
        source,
        11,
        "native",
        new AbortController().signal,
        () => undefined,
      ),
    ).rejects.toThrow("continued after publication");
    expect(vi.mocked(fetch).mock.calls[1]?.[0]).toBe(
      "/api/daemon/web-download?ticket=resolved-before-failure",
    );
  });

  it.each([
    ["version", { "X-Docbank-Content-Version": node.current_version_id ?? "" }, content],
    ["declared size", { "X-Docbank-Blob-Size": String(source.size + 1) }, content],
    ["Content-Length header", { "Content-Length": String(source.size - 1) }, content],
    [
      "short body",
      { "Content-Length": String(source.size) },
      content.subarray(0, content.length - 1),
    ],
    [
      "digest",
      {
        "Content-Digest": `sha-256=:${createHash("sha256").update("wrong").digest("base64")}:`,
      },
      content,
    ],
  ])("rejects a wrong received %s", async (_case, headers, bytes) => {
    vi.stubGlobal(
      "fetch",
      vi
        .fn()
        .mockResolvedValueOnce(ready())
        .mockResolvedValueOnce(body(headers, bytes))
        .mockResolvedValueOnce(new Response(null, { status: 204 })),
    );

    await expect(
      readVerifiedPreview(
        "browser-session",
        source,
        11,
        new AbortController().signal,
        () => undefined,
      ),
    ).rejects.toThrow("disagreed with the selected document");
  });

  it("decodes verified text", async () => {
    vi.stubGlobal("fetch", vi.fn().mockResolvedValueOnce(ready()).mockResolvedValueOnce(body()));

    await expect(
      readVerifiedPreview(
        "browser-session",
        source,
        11,
        new AbortController().signal,
        () => undefined,
      ),
    ).resolves.toEqual({
      kind: "text",
      text: "historical selected bytes\n",
      mediaType: "text/plain",
    });
  });

  it.each([
    ["UTF-16LE", [0xff, 0xfe, 0x66, 0x00, 0xf6, 0x00]],
    ["UTF-16BE", [0xfe, 0xff, 0x00, 0x66, 0x00, 0xf6]],
    ["windows-1252", [0x84, 0x66, 0xf6, 0x93], "„fö“"],
    ["iso-8859-1", [0x66, 0xf6]],
    ["utf-8", [0xef, 0xbb, 0xbf, 0x66, 0xff], "f\uFFFD"],
  ])("decodes verified %s text", async (encoding, encoded, want = "fö") => {
    const bytes = new Uint8Array(encoded);
    const blobHash = createHash("sha256").update(bytes).digest("hex");
    const mimeType = `text/plain; charset=${encoding}`;
    const encodedSource = { ...source, mimeType, blobHash, size: bytes.length };
    vi.stubGlobal(
      "fetch",
      vi
        .fn()
        .mockResolvedValueOnce(
          new Response(
            `${JSON.stringify({
              phase: "ready",
              received: bytes.length,
              total: bytes.length,
              url: "/api/daemon/web-download/file?ticket=encoded",
              name: source.name,
              version_id: source.versionID,
              blob_hash: blobHash,
            })}\n`,
          ),
        )
        .mockResolvedValueOnce(
          body(
            {
              "Content-Digest": `sha-256=:${createHash("sha256").update(bytes).digest("base64")}:`,
              "X-Docbank-Blob-Hash": blobHash,
              "X-Docbank-Blob-Size": String(bytes.length),
            },
            bytes,
          ),
        ),
    );

    await expect(
      readVerifiedPreview(
        "browser-session",
        encodedSource,
        11,
        new AbortController().signal,
        () => undefined,
      ),
    ).resolves.toMatchObject({ kind: "text", text: want });
  });

  describe("archive entry", () => {
    const entryBytes = new TextEncoder().encode("entry bytes\n");
    const entryHash = createHash("sha256").update(entryBytes).digest("hex");
    const entry = { path: "notes/a+b & c.txt", size: entryBytes.length };

    function entryReady(hash = entryHash, overrides: Record<string, unknown> = {}): Response {
      return new Response(
        `${JSON.stringify({
          phase: "ready",
          received: entry.size,
          total: entry.size,
          url: "/api/daemon/web-download/file?ticket=entry",
          name: "a+b & c.txt",
          version_id: source.versionID,
          blob_hash: hash,
          ...overrides,
        })}\n`,
      );
    }

    function entryBody(headers: Record<string, string> = {}, bytes = entryBytes): Response {
      return new Response(bytes, {
        headers: {
          "Content-Type": "text/plain; charset=utf-8",
          "Content-Length": String(bytes.length),
          "Content-Digest": `sha-256=:${createHash("sha256").update(entryBytes).digest("base64")}:`,
          "X-Docbank-Content-Version": source.versionID,
          "X-Docbank-Blob-Hash": entryHash,
          "X-Docbank-Blob-Size": String(entry.size),
          ...headers,
        },
      });
    }

    const read = () =>
      readVerifiedPreview(
        "browser-session",
        source,
        11,
        new AbortController().signal,
        () => undefined,
        undefined,
        entry,
      );

    it("names the entry under the archive authority and verifies the entry's own hash", async () => {
      vi.stubGlobal(
        "fetch",
        vi.fn().mockResolvedValueOnce(entryReady()).mockResolvedValueOnce(entryBody()),
      );

      await expect(read()).resolves.toEqual({
        kind: "text",
        text: "entry bytes\n",
        mediaType: "text/plain",
        sha256: entryHash,
      });
      const [, init] = vi.mocked(fetch).mock.calls[0];
      expect(JSON.parse(String(init?.body))).toEqual({
        node_id: 7,
        revision: 11,
        version_id: source.versionID,
        blob_hash: source.blobHash,
        size: source.size,
        zip_entry: entry.path,
        purpose: "preview",
      });
    });

    it("rejects entry bytes that do not match the announced hash", async () => {
      const forged = new TextEncoder().encode("forged byte\n");
      vi.stubGlobal(
        "fetch",
        vi
          .fn()
          .mockResolvedValueOnce(entryReady())
          .mockResolvedValueOnce(
            entryBody(
              {
                "Content-Digest": `sha-256=:${createHash("sha256").update(forged).digest("base64")}:`,
              },
              forged,
            ),
          )
          .mockResolvedValue(new Response(null, { status: 204 })),
      );

      await expect(read()).rejects.toThrow("disagreed with the selected document");
      expect(vi.mocked(fetch).mock.calls.at(-1)?.[1]?.method).toBe("DELETE");
    });

    it("rejects a Content-Digest that names other bytes", async () => {
      vi.stubGlobal(
        "fetch",
        vi
          .fn()
          .mockResolvedValueOnce(entryReady())
          .mockResolvedValueOnce(entryBody({ "Content-Digest": `sha-256=:${digest}:` }))
          .mockResolvedValue(new Response(null, { status: 204 })),
      );

      await expect(read()).rejects.toThrow("disagreed with the selected document");
    });

    it("rejects a ready event for another archive version, size, or a malformed hash", async () => {
      for (const overrides of [
        { version_id: node.current_version_id },
        { received: entry.size + 1, total: entry.size + 1 },
        { blob_hash: "not-a-hash" },
      ]) {
        vi.stubGlobal("fetch", vi.fn().mockResolvedValueOnce(entryReady(entryHash, overrides)));
        await expect(read()).rejects.toThrow("disagreed with the selected document");
      }
    });

    it("explains an unsupported entry reported by the prepare stream", async () => {
      vi.stubGlobal(
        "fetch",
        vi
          .fn()
          .mockResolvedValueOnce(
            new Response(
              `${JSON.stringify({ phase: "error", code: "preview_unsupported", detail: "unsupported" })}\n`,
            ),
          ),
      );
      await expect(read()).rejects.toThrow(/This entry has no browser preview.*HTTP API/);
    });

    it("does not preview an entry whose received type is not previewable", async () => {
      vi.stubGlobal(
        "fetch",
        vi
          .fn()
          .mockResolvedValueOnce(entryReady())
          .mockResolvedValueOnce(entryBody({ "Content-Type": "application/zip" }))
          .mockResolvedValue(new Response(null, { status: 204 })),
      );

      await expect(read()).rejects.toThrow("This entry can't be previewed in the browser");
    });
  });

  it("cancels a ready ticket when the selected source is aborted before body receipt", async () => {
    const controller = new AbortController();
    vi.stubGlobal(
      "fetch",
      vi
        .fn()
        .mockResolvedValueOnce(ready("cancel-me"))
        .mockImplementationOnce(
          async (_path, init) =>
            new Promise<Response>((_resolve, reject) => {
              init?.signal?.addEventListener("abort", () =>
                reject(new DOMException("cancelled", "AbortError")),
              );
              controller.abort();
            }),
        )
        .mockResolvedValueOnce(new Response(null, { status: 204 })),
    );

    await expect(
      readVerifiedPreview("browser-session", source, 11, controller.signal, () => undefined),
    ).rejects.toMatchObject({ name: "AbortError" });
    expect(vi.mocked(fetch).mock.calls[2]?.[0]).toBe("/api/daemon/web-download?ticket=cancel-me");
    expect(vi.mocked(fetch).mock.calls[2]?.[1]?.method).toBe("DELETE");
  });

  it("uses authenticated owner cancellation for a known ready ticket", async () => {
    vi.stubGlobal("fetch", vi.fn().mockResolvedValue(new Response(null, { status: 204 })));

    await cancelPreparedDownload("browser-session", {
      url: "/api/daemon/web-download/file?ticket=known",
      name: source.name,
      versionID: source.versionID,
      blobHash: source.blobHash,
      size: source.size,
    });

    const [path, init] = vi.mocked(fetch).mock.calls[0];
    expect(path).toBe("/api/daemon/web-download?ticket=known");
    expect(init?.method).toBe("DELETE");
    expect(new Headers(init?.headers).get("X-Docbank-Web-Session")).toBe("browser-session");
  });
  it("checks image/webp original eligibility through the existing browser download", async () => {
    const mimeType = "image/webp";
    Object.defineProperty(URL, "createObjectURL", {
      configurable: true,
      value: vi.fn(() => "blob:verified-original"),
    });
    vi.stubGlobal(
      "fetch",
      vi
        .fn()
        .mockResolvedValueOnce(ready())
        .mockResolvedValueOnce(body({ "Content-Type": mimeType })),
    );
    const result = await readVerifiedPreview(
      "browser-session",
      { ...source, mimeType },
      11,
      new AbortController().signal,
      () => {},
    );
    expect(result).toEqual({ kind: "image", url: "blob:verified-original", mediaType: mimeType });
    expect(URL.createObjectURL).toHaveBeenCalledOnce();
  });

  it.each([
    ["application/x-ndjson", '{"seq":1}\n{"seq":2}\n'],
    ["application/jsonl", '{"seq":1}\n{"seq":2}\n'],
    ["application/xml", '<?xml version="1.0"?><root/>'],
    ["application/yaml", "name: studio\n"],
    ["application/x-tex", "\\documentclass{article}\n"],
  ])("previews detected %s text files as verified text", async (mimeType, text) => {
    const bytes = new TextEncoder().encode(text);
    const hash = createHash("sha256").update(bytes).digest("hex");
    const typedSource: SelectedSource = {
      ...source,
      mimeType,
      blobHash: hash,
      size: bytes.length,
    };
    const readyResponse = new Response(
      `${JSON.stringify({
        phase: "ready",
        received: typedSource.size,
        total: typedSource.size,
        url: "/api/daemon/web-download/file?ticket=detected-text",
        name: typedSource.name,
        version_id: typedSource.versionID,
        blob_hash: typedSource.blobHash,
      })}\n`,
      { status: 200, headers: { "Content-Type": "application/x-ndjson" } },
    );
    const bodyResponse = new Response(bytes, {
      status: 200,
      headers: {
        "Content-Type": mimeType,
        "Content-Length": String(typedSource.size),
        "Content-Digest": `sha-256=:${createHash("sha256").update(bytes).digest("base64")}:`,
        "X-Docbank-Content-Version": typedSource.versionID,
        "X-Docbank-Blob-Hash": typedSource.blobHash,
        "X-Docbank-Blob-Size": String(typedSource.size),
      },
    });
    vi.stubGlobal(
      "fetch",
      vi.fn().mockResolvedValueOnce(readyResponse).mockResolvedValueOnce(bodyResponse),
    );

    await expect(
      readVerifiedPreview(
        "browser-session",
        typedSource,
        11,
        new AbortController().signal,
        () => undefined,
      ),
    ).resolves.toEqual({ kind: "text", text, mediaType: mimeType });
  });

  it.each([
    ["application/yaml; charset=latin1", "unsupported character set"],
    ["application/xml; charset=latin1", "unsupported character set"],
    ["application/xhtml+xml", "no preview"],
    ["application/rtf", "no preview"],
    ["text/html", "no preview"],
  ])("keeps preview restrictions for %s", async (mimeType, expectedError) => {
    await expect(
      readVerifiedPreview(
        "browser-session",
        { ...source, mimeType },
        11,
        new AbortController().signal,
        () => undefined,
      ),
    ).rejects.toThrow(expectedError);
  });
});
