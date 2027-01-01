import { createHash } from "node:crypto";
import { readFileSync } from "node:fs";
import { afterEach, expect, it, vi } from "vite-plus/test";
import {
  readVerifiedRenditionText,
  resolveRenditionText,
  type ReadyRenditionText,
  type RenditionObservation,
} from "./renditionText.js";
import type { SelectedSource } from "./selectedSource.js";

afterEach(() => {
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

const source: SelectedSource = {
  kind: "snapshot",
  key: "snapshot:7:version",
  nodeID: 7,
  mutationRevision: 3,
  versionID: "11111111-1111-4111-8111-111111111111",
  blobHash: "a".repeat(64),
  size: 25,
  name: "evidence.txt",
  path: "/evidence.txt",
  mimeType: "text/plain; charset=utf-8",
  modifiedAt: "2026-09-11T12:00:00Z",
  observedAt: "2026-09-11T12:00:00Z",
  originalTags: [],
  collectionIDs: [],
};
const observation: RenditionObservation = {
  configuration: "configured",
  profileFingerprint: "b".repeat(64),
  generationID: "c".repeat(64),
  coverageState: "complete",
  attachmentID: "d".repeat(64),
  buildID: "e".repeat(64),
};
const artifact = {
  id: `artifact_${"f".repeat(64)}`,
  sha256: "0".repeat(64),
  size: 0,
  media_type: "text/markdown; charset=utf-8",
};

function receipt(overrides: Record<string, unknown> = {}): Record<string, unknown> {
  return {
    $schema: "https://example.test/schemas/RenditionTextReceipt.json",
    state: "ready",
    source: {
      node_id: 7,
      revision: 9,
      version_id: source.versionID,
      blob_hash: source.blobHash,
      size: source.size,
      media_type: source.mimeType,
    },
    profile: {
      name: "archive",
      configuration: "configured",
      fingerprint: observation.profileFingerprint,
    },
    generation_id: observation.generationID,
    attachment_id: observation.attachmentID,
    build_id: observation.buildID,
    artifact,
    ...overrides,
  };
}

it("resolves an exact snapshot rendition and submits every observed authority", async () => {
  const fetchMock = vi.spyOn(globalThis, "fetch").mockResolvedValue(Response.json(receipt()));
  const resolved = await resolveRenditionText(
    "session",
    source,
    9,
    "archive",
    observation,
    new AbortController().signal,
  );
  expect(resolved.state).toBe("ready");
  const [, init] = fetchMock.mock.calls[0] ?? [];
  expect(JSON.parse(String(init?.body))).toEqual({
    node_id: 7,
    revision: 9,
    version_id: source.versionID,
    blob_hash: source.blobHash,
    size: source.size,
    profile: "archive",
    observed: {
      configuration: "configured",
      profile_fingerprint: observation.profileFingerprint,
      generation_id: observation.generationID,
      coverage_state: "complete",
      attachment_id: observation.attachmentID,
      build_id: observation.buildID,
    },
  });
});

it("accepts built-in PDF, email, and web page text for a saved result that recorded no rendition", async () => {
  const pdf = { ...source, mimeType: "application/pdf; version=1.7" };
  const reply = receipt({
    source: { ...(receipt().source as object), media_type: pdf.mimeType },
    profile: { name: "docbank-pdf-text", configuration: "configured", fingerprint: "9".repeat(64) },
  });
  vi.spyOn(globalThis, "fetch").mockImplementation(async () => Response.json(reply));
  const unrecorded: RenditionObservation = {
    configuration: "configured",
    profileFingerprint: observation.profileFingerprint,
    coverageState: "unprocessed",
  };
  const signal = new AbortController().signal;

  await expect(
    resolveRenditionText("session", pdf, 9, "", unrecorded, signal),
  ).resolves.toMatchObject({ profile: { name: "docbank-pdf-text" } });
  await expect(resolveRenditionText("session", pdf, 9, "", observation, signal)).rejects.toThrow(
    "profile does not match",
  );
  const mail = { ...source, mimeType: "message/rfc822; charset=utf-8" };
  reply.source = { ...(receipt().source as object), media_type: mail.mimeType };
  reply.profile = {
    name: "email-body-v1",
    configuration: "configured",
    fingerprint: "9".repeat(64),
  };
  await expect(
    resolveRenditionText("session", mail, 9, "", unrecorded, signal),
  ).resolves.toMatchObject({ profile: { fingerprint: "9".repeat(64) } });
  reply.source = { ...(receipt().source as object), media_type: pdf.mimeType };
  // Only an answer from a reader can stand in for the saved one.
  reply.profile = {
    name: "notes-pdf-pages",
    configuration: "profile_required",
    fingerprint: "9".repeat(64),
  };
  await expect(resolveRenditionText("session", pdf, 9, "", unrecorded, signal)).rejects.toThrow(
    "profile does not match",
  );

  const page = { ...source, name: "page.mht" };
  const name = "docbank-web-page-text";
  reply.source = receipt().source;
  reply.profile = { name, configuration: "configured", fingerprint: "9".repeat(64) };
  const read = (profile: string, selection: RenditionObservation) =>
    resolveRenditionText("session", page, 9, profile, selection, signal);
  await expect(read("", unrecorded)).resolves.toMatchObject({ profile: { name } });
  await expect(read("archive", unrecorded)).rejects.toThrow("profile does not match");
  await expect(read("", { ...unrecorded, attachmentID: observation.attachmentID })).rejects.toThrow(
    "profile does not match",
  );
  await expect(read("", { ...unrecorded, buildID: observation.buildID })).rejects.toThrow(
    "profile does not match",
  );
});

it("accepts the worker's bounded digest-form artifact identity", async () => {
  vi.spyOn(globalThis, "fetch").mockResolvedValue(
    Response.json(
      receipt({
        artifact: { ...artifact, id: "f".repeat(64) },
      }),
    ),
  );
  await expect(
    resolveRenditionText(
      "session",
      source,
      9,
      "archive",
      observation,
      new AbortController().signal,
    ),
  ).resolves.toMatchObject({ state: "ready", artifact: { id: "f".repeat(64) } });
});

it("validates page fields", async () => {
  const fetchMock = vi.spyOn(globalThis, "fetch");
  const signal = new AbortController().signal;
  const resolve = (fields: Record<string, unknown>) => {
    fetchMock.mockResolvedValueOnce(Response.json(receipt(fields)));
    return resolveRenditionText("session", source, 9, "archive", observation, signal);
  };
  for (const [fields, expected] of [
    [{ pages_without_text: [2, 3] }, { pagesWithoutText: [2, 3] }],
    [{ page_coverage: "unavailable" }, { pageCoverage: "unavailable" }],
    [
      { state: "unprocessed", artifact: undefined, pages_without_text: [2] },
      { state: "unprocessed", pagesWithoutText: [2] },
    ],
    [
      { state: "unprocessed", artifact: undefined, page_coverage: "unavailable" },
      { state: "unprocessed", pageCoverage: "unavailable" },
    ],
  ]) {
    await expect(resolve(fields)).resolves.toMatchObject(expected);
  }
  for (const fields of [{ pages_without_text: [0] }, { page_coverage: "invalid" }]) {
    await expect(resolve(fields)).rejects.toThrow(/Malformed rendition text receipt/);
  }
});

it.each([
  ["source", receipt({ source: { ...(receipt().source as object), blob_hash: "1".repeat(64) } })],
  ["generation", receipt({ generation_id: "1".repeat(64) })],
  ["artifact fields", receipt({ artifact: { ...artifact, extra: true } })],
  ["unknown receipt field", receipt({ extra: true })],
  ["invalid schema link", receipt({ $schema: "" })],
  ["unbounded artifact identity", receipt({ artifact: { ...artifact, id: "x".repeat(129) } })],
])("rejects a mismatched or widened %s receipt", async (_name, value) => {
  vi.spyOn(globalThis, "fetch").mockResolvedValue(Response.json(value));
  await expect(
    resolveRenditionText(
      "session",
      source,
      9,
      "archive",
      observation,
      new AbortController().signal,
    ),
  ).rejects.toThrow(/Malformed rendition text receipt/);
});

function renditionArtifact(
  markdown: string,
  completeness = "complete",
  image = false,
  buildID = observation.buildID,
) {
  const entries = image
    ? [
        ["    ALPHA", "Visible text (best-effort transcription)"],
        ["next\\", "Literal description"],
        ["flames.", "Possible meaning (interpretation)"],
        ["\n\n  indented", "Uncertainty and missing context"],
      ].map(([text, title], index) => {
        const offset = markdown.indexOf(text);
        const prefix = markdown.slice(0, offset);
        return {
          key: `unit_${createHash("sha256").update(String(index)).digest("hex")}`,
          kind: "generic",
          title,
          line: prefix.split("\n").length,
          byte: Buffer.byteLength(prefix),
        };
      })
    : [{ key: "page:1", kind: "page", line: 1, byte: 0 }];
  const envelope = {
    docbank: {
      contract: "docbank-sanitized-markdown/v1",
      source: {
        sha256: source.blobHash,
        format: image ? "png" : "txt",
        media_type: image ? "image/png" : "text/plain",
      },
      rendition: {
        build_id: buildID,
        rendition_request_fingerprint: "a".repeat(64),
        evidence_lexical_fingerprint: "b".repeat(64),
        normalized_evidence_contract: "normalized-evidence/v1",
        body_sha256: createHash("sha256").update(markdown).digest("hex"),
        completeness,
        truncated: false,
      },
      document: { unit_kind: image ? "generic" : "page", unit_count: image ? 4 : 1 },
      navigation: {
        offset_base: "body",
        complete: true,
        entries,
      },
    },
  };
  return new TextEncoder().encode(`---\n${JSON.stringify(envelope)}\n---\n${markdown}`);
}

async function readArtifact(
  bytes: Uint8Array<ArrayBuffer>,
  providerID?: string,
  selected = source,
): Promise<string> {
  const digest = createHash("sha256").update(bytes).digest("hex");
  const ready = await resolveReady(bytes.length, digest, selected);
  const headers = renditionHeaders(ready, digest, bytes);
  if (providerID !== undefined) headers.set("X-Docbank-Rendition-Provider-ID", providerID);
  vi.spyOn(globalThis, "fetch").mockResolvedValue(new Response(bytes, { headers }));
  const signal = new AbortController().signal;
  return readVerifiedRenditionText("session", selected, 9, ready, signal, vi.fn());
}

it("returns verified inert rendition text", async () => {
  await expect(
    readArtifact(renditionArtifact("Verified <script>alert('blocked')</script>")),
  ).resolves.toBe("Verified <script>alert('blocked')</script>");
});

it("shows the email reader's saved page text without frontmatter", async () => {
  const mail = { ...source, name: "export.doc", path: "/export.doc", mimeType: "message/rfc822" };
  // Markdown published by the email reader for a synthetic Confluence export.
  const text =
    "Exported From Confluence\n\nRunbook\n\nRestart the orchard service, then check the café log.\n";
  const bytes = new TextEncoder().encode("```\n" + text + "```\n");
  await expect(readArtifact(bytes, undefined, mail)).resolves.toBe(text);
});

it("shows the producer's image understanding text exactly as transcribed", async () => {
  const markdown = readFileSync(
    "../document/testdata/image-understanding-reader.golden.md",
    "utf8",
  );
  const expected =
    "# Machine-generated image understanding\n\n" +
    "This is a model interpretation of an image, not verified source testimony. Possible meaning is uncertain without conversation context and does not establish anyone's beliefs, endorsement, or intent.\n\n" +
    "Configured model: synthetic<&>" +
    "m".repeat(243) +
    "\n\n" +
    "## Visible text (best-effort transcription)\n\n" +
    "    ALPHA\n    BETA\n  literal \\# text\n```\ninside\n````\n\n\n\n\n---\n\n" +
    "## Literal description\n\nnext\\\nline\n~~~\ntext\t\n\n\n---\n\n" +
    "## Possible meaning (interpretation)\n\nflames. C:\\dir \\a\n\t\tline (1)  \n\n---\n\n" +
    "## Uncertainty and missing context\n\n\n\n  indented\t\nends in a backslash\\\nand two\\\\\n``````\n\\# not a heading \\* \\` \\\\\n";
  await expect(
    readArtifact(
      renditionArtifact(markdown, "degraded_provenance", true),
      "compatible-vision.understand-v1",
      { ...source, name: "evidence.png", path: "/evidence.png", mimeType: "image/png" },
    ),
  ).resolves.toBe(expected);
});

it("unfences supplied scan text without interpreting its markup", async () => {
  const text = "Pet deposit\n<non-refundable> **$250**";
  await expect(
    readArtifact(
      renditionArtifact("```\n" + text + "\n```", "degraded_provenance"),
      "supplied-text.in-process-v1",
    ),
  ).resolves.toBe(text);
});

it.each([
  ["a PDF page", "pdftext.in-process-v1", "application/pdf"],
  ["a text file", "plaintext.in-process-v1", "text/plain; charset=utf-8"],
  ["a recording", "supplied-captions.in-process-v1", "audio/mp4"],
])("shows %s as its plain text", async (_name, providerID, mimeType) => {
  const text = "Sam: <inaudible> cost\\, \\$7\nnext line";
  const block = "```\n" + text + "\n```";
  await expect(
    readArtifact(renditionArtifact(`${block}\n\n---\n\n${block}\n`), providerID, {
      ...source,
      mimeType,
    }),
  ).resolves.toBe(`${text}\n\n---\n\n${text}\n`);
});

it("shows saved text as the document wrote it and leaves its code alone", async () => {
  const fence = '```py\nre.compile(r"\\d+\\.\\d+")\n\\\\server\\share\n```';
  const span = "`find . -name \\*.go`";
  // A literal backtick, then an escaped backslash, each right before a code span.
  const adjacent = "\\``x\\.y` QX\\-4471 `z`\n\\\\`x\\.y`";
  const markdown = `Vendor\\: Acme \\$1\\,250\\.00 QX\\-4471 C:\\\\dir\n${fence}\n\\\`not code\\. ${span} end\\.\n${adjacent}\n`;
  await expect(readArtifact(renditionArtifact(markdown), "pdftext.in-process-v1")).resolves.toBe(
    `Vendor: Acme $1,250.00 QX-4471 C:\\dir\n${fence}\n\`not code. ${span} end.\n\`\`x\\.y\` QX-4471 \`z\`\n\\\`x\\.y\`\n`,
  );
});

it.each(["body digest", "generation header"])("rejects a wrong %s", async (problem) => {
  const expected = new TextEncoder().encode("expected text");
  const digest = createHash("sha256").update(expected).digest("hex");
  const ready = await resolveReady(expected.length, digest);
  const headers = renditionHeaders(ready, digest, expected);
  const bytes = problem === "body digest" ? new TextEncoder().encode("different txt") : expected;
  if (problem === "generation header")
    headers.set("X-Docbank-Rendition-Generation", "9".repeat(64));
  vi.spyOn(globalThis, "fetch").mockResolvedValue(new Response(bytes, { headers }));
  await expect(
    readVerifiedRenditionText("session", source, 9, ready, new AbortController().signal, vi.fn()),
  ).rejects.toThrow(/disagreed with the selected rendition/);
});

async function resolveReady(size: number, digest: string, selected = source) {
  vi.spyOn(globalThis, "fetch").mockResolvedValueOnce(
    Response.json(
      receipt({
        source: { ...(receipt().source as object), media_type: selected.mimeType },
        artifact: {
          ...artifact,
          sha256: digest,
          size,
        },
      }),
    ),
  );
  const resolved = await resolveRenditionText(
    "session",
    selected,
    9,
    "archive",
    observation,
    new AbortController().signal,
  );
  if (resolved.state !== "ready") throw new Error("ready fixture expected");
  return resolved;
}

function renditionHeaders(
  ready: NonNullable<ReadyRenditionText["scanned"]>,
  digest: string,
  bytes: Uint8Array,
): Headers {
  return new Headers({
    "Content-Type": "text/markdown; charset=utf-8",
    "Content-Length": String(bytes.length),
    "Content-Digest": `sha-256=:${createHash("sha256").update(bytes).digest("base64")}:`,
    "X-Docbank-Rendition-SHA256": digest,
    "X-Docbank-Rendition-Size": String(bytes.length),
    "X-Docbank-Rendition-Profile": ready.profile.fingerprint,
    "X-Docbank-Rendition-Generation": ready.generationID,
    "X-Docbank-Rendition-Attachment": ready.attachmentID,
    "X-Docbank-Rendition-Build": ready.buildID,
    "X-Docbank-Rendition-Artifact": ready.artifact.id,
  });
}

it("interleaves verified PDF sections and keeps only typed text on shared pages", async () => {
  const pdf = { ...source, mimeType: "application/pdf" };
  const signal = new AbortController().signal;
  // A page's own rule stays inside its block and does not end the page.
  const typed = renditionArtifact("```\nStart\n\n---\n\ncontinued\n```\n\n---\n\nFooter\n");
  const scanBuild = "3".repeat(64);
  // Code blocks that are only part of a page do not join two pages.
  const signature = "Signature\n\n```text\nA\n```";
  const scanText = `${signature}\n\n---\n\n\`\`\`text\nTerms\n\`\`\`\n`;
  const scan = renditionArtifact(scanText, "complete", false, scanBuild);
  const file = (bytes: Uint8Array, pages: number[]) => ({
    ...artifact,
    pages,
    size: bytes.length,
    sha256: createHash("sha256").update(bytes).digest("hex"),
  });
  const reply = receipt({
    source: { ...(receipt().source as object), media_type: pdf.mimeType },
    profile: { ...(receipt().profile as object), name: "docbank-pdf-text" },
    generation_id: "",
    artifact: file(typed, [1, 3]),
    scanned: {
      profile_fingerprint: "1".repeat(64),
      attachment_id: "2".repeat(64),
      build_id: scanBuild,
      artifact: { ...file(scan, [2, 3]), id: `artifact_${"4".repeat(64)}` },
    },
  });
  const fetch = vi.spyOn(globalThis, "fetch").mockResolvedValueOnce(Response.json(reply));
  const ready = await resolveRenditionText("session", pdf, 9, "", undefined, signal);
  if (ready.state !== "ready" || !ready.scanned) throw new Error("expected both readings");
  const typedHeaders = renditionHeaders(ready, ready.artifact.sha256, typed);
  typedHeaders.set("X-Docbank-Rendition-Provider-ID", "pdftext.in-process-v1");
  const first = () => new Response(typed, { headers: typedHeaders });
  const headers = renditionHeaders(ready.scanned, ready.scanned.artifact.sha256, scan);
  const lost = vi.fn();
  const read = () => readVerifiedRenditionText("session", pdf, 9, ready, signal, lost);
  fetch.mockResolvedValueOnce(first()).mockResolvedValueOnce(new Response(scan, { headers }));
  await expect(read()).resolves.toBe(
    `Start\n\n---\n\ncontinued\n\n---\n\n${signature}\n\n---\n\nFooter\n`,
  );

  fetch.mockResolvedValueOnce(first()).mockRejectedValueOnce(new Error("missing scan"));
  await expect(read()).resolves.toBe("Start\n\n---\n\ncontinued\n\n---\n\nFooter\n");

  const timer = new AbortController();
  vi.spyOn(AbortSignal, "timeout").mockReturnValueOnce(timer.signal);
  fetch.mockResolvedValueOnce(first()).mockImplementationOnce(async (_, init) => {
    timer.abort(new DOMException("Timed out", "TimeoutError"));
    init?.signal?.throwIfAborted();
    return new Response(scan, { headers });
  });
  await expect(read()).resolves.toBe("Start\n\n---\n\ncontinued\n\n---\n\nFooter\n");
  expect(signal.aborted).toBe(false);

  ready.scanned.artifact.pages = [2];
  fetch.mockResolvedValueOnce(first()).mockResolvedValueOnce(new Response(scan, { headers }));
  await expect(read()).resolves.toBe("Start\n\n---\n\ncontinued\n\n---\n\nFooter\n");
  expect(lost).toHaveBeenCalledTimes(3);
});

it("keeps the saved attachment for a configured reader named supplied-text", async () => {
  const name = "supplied-text";
  const profile = {
    name,
    configuration: "configured",
    fingerprint: observation.profileFingerprint,
  };
  vi.spyOn(globalThis, "fetch")
    .mockResolvedValueOnce(Response.json(receipt({ profile })))
    .mockResolvedValueOnce(Response.json(receipt({ profile, attachment_id: "1".repeat(64) })));
  const resolve = () =>
    resolveRenditionText("session", source, 9, name, observation, new AbortController().signal);
  await expect(resolve()).resolves.toMatchObject({ state: "ready" });
  await expect(resolve()).rejects.toThrow("rendition identities do not match");
});
