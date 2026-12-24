import { afterEach, describe, expect, it, vi } from "vite-plus/test";
import { cleanup, fireEvent, render, screen, within } from "@testing-library/svelte";
import EmailViewer from "./EmailViewer.svelte";
import { readEmailMetadata } from "./email-viewer.js";
import VersionHistoryDrawer from "./VersionHistoryDrawer.svelte";
import { offerPreparedDownload } from "./download.js";
import { selectedSourceFromNode } from "./selectedSource.js";
import { node, version } from "./version-test-fixtures.js";

vi.mock("./email-viewer.js", async (importOriginal) => ({
  ...(await importOriginal<typeof import("./email-viewer.js")>()),
  readEmailMetadata: vi.fn(async () => ({
    version: emailVersion,
    evidence: {
      inventory: {
        root_path: "1",
        parts: [{ path: "1", content_id: {}, diagnostics: [] }],
        messages: [
          { path: "1", alternatives: [], diagnostics: [], fields: [], date: { state: "missing" } },
        ],
        diagnostics: [],
      },
    },
  })),
}));
vi.mock("./download.js", async (importOriginal) => ({
  ...(await importOriginal<typeof import("./download.js")>()),
  offerPreparedDownload: vi.fn(),
}));

const emailVersion = {
  ...version("11111111-1111-4111-8111-111111111111", 1, "content_create", "a"),
  mime_type: "message/rfc822",
};
const emailNode = {
  ...node,
  name: "message.eml",
  mime_type: "message/rfc822",
  current_version_id: emailVersion.id,
  blob_hash: emailVersion.blob_hash,
};
const receipt = {
  source: {
    node_id: node.id,
    size: emailVersion.size,
    version_id: emailVersion.id,
    sha256: emailVersion.blob_hash,
  },
  attachment_id: "c".repeat(64),
  profile_fingerprint: "e".repeat(64),
  binding: { generation_id: "f".repeat(64), recipe: { paper: "A4" } },
  output: { pdf_sha256: "6".repeat(64), pdf_size: 100, pages: 2 },
};

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

describe.each(["email view", "version history"])("%s email PDF", (view) => {
  it.each([false, true])(
    "shows rendering only when configured (%s) and downloads a saved PDF",
    async (configured) => {
      const fetchMock = vi.spyOn(globalThis, "fetch").mockImplementation(async (input) => {
        const path = String(input);
        if (path === "/api/v1/email-pdf/runtime") return Response.json({ configured });
        if (path === `/api/v1/email-pdfs/${emailVersion.id}`) return Response.json([receipt]);
        if (path === `/api/v1/nodes/${node.id}`) return Response.json(emailNode);
        if (path.includes("/versions?"))
          return Response.json({ items: [emailVersion], total: 1, limit: 1000, offset: 0 });
        if (path === "/api/daemon/web-download")
          return Response.json({
            phase: "ready",
            received: 100,
            total: 100,
            url: "/api/daemon/web-download/file?ticket=test",
            name: "message.pdf",
            version_id: emailVersion.id,
            blob_hash: receipt.output.pdf_sha256,
          });
        throw new Error(`Unexpected request: ${path}`);
      });
      if (view === "email view") {
        render(EmailViewer, {
          session: "session",
          source: selectedSourceFromNode(emailNode, "/message.eml"),
          authorizationRevision: emailNode.revision,
          onattachments: vi.fn(),
          onauthfailure: vi.fn(),
        });
      } else {
        render(VersionHistoryDrawer, {
          session: "session",
          node: emailNode,
          path: "/message.eml",
          onclose: vi.fn(),
          onauthfailure: vi.fn(),
        });
        await fireEvent.click(await screen.findByRole("button", { name: /^Details for Created/ }));
      }
      if (configured) {
        expect(await screen.findByRole("button", { name: /Render PDF/ })).toBeTruthy();
      }
      const panel = await screen.findByRole("region", { name: "Exact email PDF" });
      expect(Boolean(within(panel).queryByRole("button", { name: /Render PDF/ }))).toBe(configured);
      await fireEvent.click(
        await within(panel).findByRole("button", { name: /Download retained PDF/ }),
      );
      await vi.waitFor(() =>
        expect(fetchMock.mock.calls.some(([path]) => path === "/api/daemon/web-download")).toBe(
          true,
        ),
      );
      const request = fetchMock.mock.calls.find(([path]) => path === "/api/daemon/web-download");
      expect(JSON.parse(String(request?.[1]?.body))).toMatchObject({
        node_id: node.id,
        version_id: emailVersion.id,
        email_pdf_profile: receipt.profile_fingerprint,
        email_pdf_attachment: receipt.attachment_id,
      });
      expect(await within(panel).findByText(/browser save started/)).toBeTruthy();
      expect(offerPreparedDownload).toHaveBeenCalledWith(
        expect.objectContaining({ name: "message.pdf", versionID: emailVersion.id }),
      );
    },
  );
});

it("opens the body the decoder selected", async () => {
  vi.spyOn(globalThis, "fetch").mockImplementation(async (input) => {
    const path = String(input);
    if (path === `/api/v1/nodes/${node.id}`) return Response.json(emailNode);
    return Response.json([]);
  });
  const metadata = await readEmailMetadata("session", {} as never, new AbortController().signal);
  const inventory = metadata.evidence.inventory!;
  const available = { display_state: "available", display: null, diagnostics: [] };
  vi.mocked(readEmailMetadata).mockResolvedValueOnce({
    ...metadata,
    evidence: {
      ...metadata.evidence,
      inventory: {
        ...inventory,
        messages: [
          {
            ...inventory.messages[0]!,
            alternatives: [
              { ...available, part_path: "1.1", kind: "plain" },
              { ...available, part_path: "1.2", kind: "html" },
            ],
            selected_body_path: "1.1",
          },
        ],
      },
    },
  } as never);
  render(EmailViewer, {
    session: "session",
    source: selectedSourceFromNode(emailNode, "/message.eml"),
    authorizationRevision: emailNode.revision,
    onattachments: vi.fn(),
    onauthfailure: vi.fn(),
  });
  expect((await screen.findByRole("combobox", { name: /body/i })).textContent).toMatch(/plain/i);
});
