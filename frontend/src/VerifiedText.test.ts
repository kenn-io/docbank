import { createHash } from "node:crypto";
import { afterEach, expect, it, vi } from "vite-plus/test";
import { cleanup, fireEvent, render, screen } from "@testing-library/svelte";
import VerifiedText from "./VerifiedText.svelte";
import * as rendition from "./renditionText.js";
import type { SelectedSource } from "./selectedSource.js";

const source: SelectedSource = {
  kind: "live",
  key: "selected-image",
  nodeID: 7,
  mutationRevision: 3,
  versionID: "11111111-1111-4111-8111-111111111111",
  blobHash: "a".repeat(64),
  size: 50,
  name: "scan.png",
  path: "/scan.png",
  mimeType: "image/png",
  modifiedAt: "2026-09-11T12:00:00Z",
};
afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

it.each(["unconfigured", "unprocessed", "failed", "verified_empty"] as const)(
  "offers the %s text state without an empty Find toolbar",
  async (state) => {
    vi.spyOn(globalThis, "fetch").mockResolvedValue(
      Response.json({
        state,
        source: {
          node_id: 7,
          revision: 3,
          version_id: source.versionID,
          blob_hash: source.blobHash,
          size: 50,
          media_type: "image/png",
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
    );
    const onprocess = vi.fn();
    render(VerifiedText, {
      session: "session",
      source,
      authorizationRevision: 3,
      onauthfailure: vi.fn(),
      onprocess,
    });
    if (state === "unconfigured") {
      expect(await screen.findByText("Text extraction isn't set up.")).toBeTruthy();
      expect(screen.getByRole("link", { name: "Set up" }).getAttribute("href")).toBe(
        "https://docbank.ai/docs/usage/document-processing/",
      );
    } else if (state === "unprocessed") {
      await fireEvent.click(await screen.findByRole("button", { name: "Process…" }));
      expect(onprocess).toHaveBeenCalledOnce();
    } else if (state === "failed") {
      expect(
        await screen.findByText("Text processing failed for this selected version."),
      ).toBeTruthy();
      await fireEvent.click(screen.getByRole("button", { name: "Process…" }));
      expect(onprocess).toHaveBeenCalledOnce();
    } else {
      expect(
        await screen.findByText("Processing verified that this document has no readable text."),
      ).toBeTruthy();
      expect(screen.getByLabelText("Verified")).toBeTruthy();
    }
    expect(screen.queryByRole("searchbox")).toBeNull();
  },
);

it("finds text, wraps navigation, and clears the find query", async () => {
  const { createHash } = await import("node:crypto");
  const body = "Report one. Report two.";
  const envelope = {
    docbank: {
      contract: "docbank-sanitized-markdown/v1",
      source: { sha256: source.blobHash, format: "png", media_type: source.mimeType },
      rendition: {
        build_id: "e".repeat(64),
        rendition_request_fingerprint: "a".repeat(64),
        evidence_lexical_fingerprint: "b".repeat(64),
        normalized_evidence_contract: "normalized-evidence/v1",
        body_sha256: createHash("sha256").update(body).digest("hex"),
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
  const bytes = new TextEncoder().encode(`---\n${JSON.stringify(envelope)}\n---\n${body}`);
  const hash = createHash("sha256").update(bytes).digest("hex");
  vi.spyOn(globalThis, "fetch")
    .mockResolvedValueOnce(
      Response.json({
        state: "ready",
        source: {
          node_id: 7,
          revision: 3,
          version_id: source.versionID,
          blob_hash: source.blobHash,
          size: source.size,
          media_type: source.mimeType,
        },
        profile: { name: "archive", configuration: "configured", fingerprint: "b".repeat(64) },
        generation_id: "c".repeat(64),
        attachment_id: "d".repeat(64),
        build_id: "e".repeat(64),
        artifact: {
          id: "f".repeat(64),
          sha256: hash,
          size: bytes.length,
          media_type: "text/markdown; charset=utf-8",
        },
      }),
    )
    .mockResolvedValueOnce(
      new Response(bytes, {
        headers: {
          "Content-Type": "text/markdown; charset=utf-8",
          "Content-Length": String(bytes.length),
          "Content-Digest": `sha-256=:${createHash("sha256").update(bytes).digest("base64")}:`,
          "X-Docbank-Rendition-SHA256": hash,
          "X-Docbank-Rendition-Size": String(bytes.length),
          "X-Docbank-Rendition-Profile": "b".repeat(64),
          "X-Docbank-Rendition-Generation": "c".repeat(64),
          "X-Docbank-Rendition-Attachment": "d".repeat(64),
          "X-Docbank-Rendition-Build": "e".repeat(64),
          "X-Docbank-Rendition-Artifact": "f".repeat(64),
        },
      }),
    );
  Object.defineProperty(HTMLElement.prototype, "scrollIntoView", {
    configurable: true,
    value: vi.fn(),
  });
  render(VerifiedText, {
    session: "synthetic",
    source,
    authorizationRevision: 3,
    onauthfailure: vi.fn(),
  });
  const input = await screen.findByLabelText("Find in verified text");
  await fireEvent.input(input, { target: { value: "report" } });
  expect(screen.getByText("1 of 2", { selector: ".kit-find-bar__counter" })).toBeTruthy();
  expect(document.querySelectorAll("mark")).toHaveLength(2);
  await fireEvent.keyDown(input, { key: "Enter" });
  expect(screen.getByText("2 of 2", { selector: ".kit-find-bar__counter" })).toBeTruthy();
  await fireEvent.click(screen.getByRole("button", { name: "Next text match" }));
  expect(screen.getByText("1 of 2", { selector: ".kit-find-bar__counter" })).toBeTruthy();
  await fireEvent.keyDown(input, { key: "Enter", shiftKey: true });
  expect(screen.getByText("2 of 2", { selector: ".kit-find-bar__counter" })).toBeTruthy();
  await fireEvent.input(input, { target: { value: "absent" } });
  expect(screen.getByText("No matches", { selector: ".kit-find-bar__counter" })).toBeTruthy();
  await fireEvent.input(input, { target: { value: "" } });
  expect(document.querySelectorAll("mark")).toHaveLength(0);
  Reflect.deleteProperty(HTMLElement.prototype, "scrollIntoView");
});

const pdf: SelectedSource = {
  ...source,
  name: "receipt.pdf",
  path: "/receipt.pdf",
  mimeType: "application/pdf",
};
const sentence = "PDFs aren't covered by search by meaning yet.";
const body = "Total due 42.";
const bodyHash = createHash("sha256").update(body).digest("hex");

// The daemon as it answers a PDF: only its own PDF reader has text.
function stubPDFDaemon(current: SelectedSource) {
  vi.spyOn(rendition, "readVerifiedRenditionText").mockResolvedValue(body);
  return vi.spyOn(globalThis, "fetch").mockImplementation(async (_input, init) => {
    const request = JSON.parse(String(init?.body)) as { profile?: string };
    const ready = request.profile === "docbank-pdf-text";
    return Response.json({
      state: ready
        ? "ready"
        : current.mimeType === "application/pdf"
          ? "unprocessed"
          : "verified_empty",
      source: {
        node_id: 7,
        revision: 3,
        version_id: current.versionID,
        blob_hash: current.blobHash,
        size: current.size,
        media_type: current.mimeType,
      },
      profile: {
        name: request.profile || "local-text",
        configuration: "configured",
        fingerprint: "b".repeat(64),
      },
      generation_id: "",
      attachment_id: ready ? "d".repeat(64) : "",
      build_id: ready ? "e".repeat(64) : "",
      ...(ready
        ? {
            artifact: {
              id: "f".repeat(64),
              sha256: bodyHash,
              size: body.length,
              media_type: "text/markdown; charset=utf-8",
            },
          }
        : {}),
    });
  });
}

const props = {
  session: "session",
  authorizationRevision: 3,
  meaningSkipsPDFs: true,
  onauthfailure: vi.fn(),
};

it.each(["", "local-text"])(
  "shows PDF text under the built-in search by meaning with profile %j",
  async (profileName) => {
    stubPDFDaemon(pdf);
    render(VerifiedText, { ...props, source: pdf, profileName, onprocess: vi.fn() });
    expect(await screen.findByText(body)).toBeTruthy();
    expect(screen.getAllByText(sentence)).toHaveLength(1);
    expect(screen.queryByRole("button", { name: "Process…" })).toBeNull();
  },
);

it.each([
  ["", false],
  ["", true],
  ["local-text", false],
  ["local-text", true],
])(
  "reads PDF text for a saved result under profile %j that recorded none (search context: %s)",
  async (profileName, searchContext) => {
    const fetchMock = stubPDFDaemon(pdf);
    render(VerifiedText, {
      ...props,
      source: pdf,
      profileName,
      observed: { configuration: "configured", profileFingerprint: "b".repeat(64) },
      searchContext,
    });
    expect(await screen.findByText(body)).toBeTruthy();
    expect(screen.queryAllByText(sentence)).toHaveLength(searchContext ? 0 : 1);
    const request = JSON.parse(String(fetchMock.mock.calls[0]?.[1]?.body)) as {
      profile: string;
      observed?: unknown;
    };
    expect(request.profile).toBe("docbank-pdf-text");
    expect(request.observed).toBeUndefined();
  },
);

it.each([
  ["another profile", "archive", {}],
  ["recorded PDF text", "local-text", { attachmentID: "d".repeat(64), buildID: "e".repeat(64) }],
])("keeps a saved result's observation of %s", async (_, profileName, recorded) => {
  const fetchMock = stubPDFDaemon(pdf);
  render(VerifiedText, {
    ...props,
    source: pdf,
    profileName,
    observed: { configuration: "configured", profileFingerprint: "b".repeat(64), ...recorded },
  });
  await vi.waitFor(() => expect(fetchMock).toHaveBeenCalled());
  const request = JSON.parse(String(fetchMock.mock.calls[0]?.[1]?.body)) as {
    profile: string;
    observed: { profile_fingerprint: string };
  };
  expect(request.profile).toBe(profileName);
  expect(request.observed.profile_fingerprint).toBe("b".repeat(64));
});

it("leaves a text file on the built-in search by meaning's profile", async () => {
  const file = { ...source, name: "notes.txt", path: "/notes.txt", mimeType: "text/plain" };
  const fetchMock = stubPDFDaemon(file);
  render(VerifiedText, {
    ...props,
    source: file,
    profileName: "local-text",
    observed: { configuration: "configured", profileFingerprint: "b".repeat(64) },
  });
  await vi.waitFor(() => expect(fetchMock).toHaveBeenCalled());
  const request = JSON.parse(String(fetchMock.mock.calls[0]?.[1]?.body)) as {
    profile: string;
    observed: { profile_fingerprint: string };
  };
  expect(request.profile).toBe("local-text");
  expect(request.observed.profile_fingerprint).toBe("b".repeat(64));
  expect(screen.queryByText(sentence)).toBeNull();
});
