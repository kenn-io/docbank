import { afterEach, describe, expect, it, vi } from "vite-plus/test";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/svelte";
import { APIError } from "./api-transport.js";
import App from "./App.svelte";
import { ExportSession } from "./exportState.js";
import DocumentInspector from "./DocumentInspector.svelte";
import DocumentReader from "./DocumentReader.svelte";
import HostedVaultWorkspace from "./HostedVaultWorkspace.svelte";
import UploadDrawer from "./UploadDrawer.svelte";
import VaultSwitcher from "./VaultSwitcher.svelte";
import VerifiedPreview from "./VerifiedPreview.svelte";
import VersionHistoryDrawer from "./VersionHistoryDrawer.svelte";
import {
  hostedNestedParentPath,
  parseHostedVaultRoute,
  validateApprovalURL,
  type HostedVaultTarget,
  type ProviderSummary,
} from "./hostedVault.js";
import * as upload from "./upload.js";
import { DaemonSocket } from "./upload-test-fixtures.js";
import { selectedSourceFromNode } from "./selectedSource.js";
import type { Node } from "./generated/docbank.js";

const vaultUUID = "22222222-2222-4222-8222-abcdef012345";
const versionUUID = "33333333-3333-4333-8333-333333333333";
const configRev = "a".repeat(64);

function requestURL(input: RequestInfo | URL): string {
  if (typeof input === "string") return input;
  if (input instanceof URL) return input.href;
  return input.url;
}

const workProvider: ProviderSummary = {
  name: "work",
  origin: "https://vaults.example.org",
  browser_origin: "https://app.example.org",
  config_revision: configRev,
};

const hostedTarget: HostedVaultTarget = {
  provider: "work",
  vaultID: vaultUUID,
  configRevision: configRev,
  name: "Team Vault",
  service: "work",
  origin: "https://vaults.example.org",
  browserOrigin: "https://app.example.org",
};

const samplePDFNode: Node = {
  id: 42,
  parent_id: 1,
  name: "contract.pdf",
  path: "/contract.pdf",
  kind: "file",
  current_version_id: versionUUID,
  blob_hash: "b".repeat(64),
  size: 128,
  mime_type: "application/pdf",
  revision: 3,
  created_at: "2026-10-01T00:00:00Z",
  modified_at: "2026-10-02T00:00:00Z",
};

const sampleEmailNode: Node = {
  ...samplePDFNode,
  id: 43,
  name: "thread.eml",
  path: "/thread.eml",
  mime_type: "message/rfc822",
};

afterEach(() => {
  vi.useRealTimers();
  cleanup();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  document.querySelectorAll('meta[name="docbank-base-path"]').forEach((el) => el.remove());
  window.history.replaceState(null, "", "/");
});

describe("hostedVault helpers", () => {
  it("validates approval URLs against normalized browser_origin", () => {
    expect(
      validateApprovalURL("https://app.example.org/approve/123?tab=1", "https://app.example.org"),
    ).toBe("https://app.example.org/approve/123?tab=1");
    expect(
      validateApprovalURL("https://APP.EXAMPLE.ORG:443/approve/123", "https://app.example.org"),
    ).toBe("https://app.example.org/approve/123");
    expect(
      validateApprovalURL(
        "https://xn--bcher-kva.example.org/approve",
        "https://bücher.example.org",
      ),
    ).toBe("https://xn--bcher-kva.example.org/approve");

    // Reject http, credentials, fragments, and mismatched origins.
    expect(
      validateApprovalURL("http://app.example.org/approve/123", "https://app.example.org"),
    ).toBeNull();
    expect(
      validateApprovalURL("https://user:pass@app.example.org/approve", "https://app.example.org"),
    ).toBeNull();
    expect(
      validateApprovalURL("https://app.example.org/approve#frag", "https://app.example.org"),
    ).toBeNull();
    expect(
      validateApprovalURL("https://app.example.org/approve#", "https://app.example.org"),
    ).toBeNull();
    expect(
      validateApprovalURL("https://evil.example.org/approve", "https://app.example.org"),
    ).toBeNull();
    expect(
      validateApprovalURL("https://app.example.org:8443/approve", "https://app.example.org"),
    ).toBeNull();
  });

  it("parses canonical hosted vault routes only", () => {
    expect(parseHostedVaultRoute(`/vaults/work/${vaultUUID}`)).toEqual({
      provider: "work",
      vaultID: vaultUUID,
    });
    expect(parseHostedVaultRoute(`/vaults/work/${vaultUUID.toUpperCase()}`)).toBeNull();
    expect(parseHostedVaultRoute("/vaults/work/00000000-0000-0000-0000-000000000000")).toBeNull();
    expect(parseHostedVaultRoute(`/vaults/bad name/${vaultUUID}`)).toBeNull();
    expect(parseHostedVaultRoute(`/vaults/work/${vaultUUID}/extra`)).toBeNull();
    expect(parseHostedVaultRoute("/")).toBeNull();
  });

  it("computes hosted nested parent paths and rejects dot segments", () => {
    expect(hostedNestedParentPath("/", "brief.txt")).toBeNull();
    expect(hostedNestedParentPath("/Projects", "brief.txt")).toBeNull();
    expect(hostedNestedParentPath("/", "Q4/Notes/brief.txt")).toBe("/Q4/Notes");
    expect(hostedNestedParentPath("/Projects", "Q4/brief.txt")).toBe("/Projects/Q4");
    expect(() => hostedNestedParentPath("/", "../escape.txt")).toThrow(/Invalid file path/);
  });
});

describe("VaultSwitcher", () => {
  it("names a service on this computer instead of showing its local address", async () => {
    render(VaultSwitcher, {
      providers: [
        workProvider,
        { ...workProvider, name: "studio-2", label: "Studio", origin: "https://127.0.0.1:8443" },
      ],
      discoveries: {
        "studio-2": {
          loading: false,
          error: "",
          code: "",
          result: {
            provider: "studio-2",
            config_revision: configRev,
            enabled: true,
            can_create: false,
            vaults: [{ id: vaultUUID, name: "Archive" }],
          },
        },
      },
      activeHosted: { provider: "studio-2", vaultID: vaultUUID },
      activeVaultName: "Archive",
      open: true,
      onselectlocal: vi.fn(),
      onselecthosted: vi.fn(),
      ondiscover: vi.fn(),
    });
    expect(screen.getByRole("button", { name: /Switch vault/ }).textContent).toMatch(
      /Archive\s*Studio/,
    );
    const menu = screen.getByRole("region", { name: "Available vaults" });
    expect(within(menu).getAllByText("Studio")).toHaveLength(1);
    expect(within(menu).getByText("vaults.example.org")).toBeTruthy();
    expect(menu.textContent).not.toMatch(/127\.0\.0\.1|studio-2/);
  });

  it("stays hidden when no providers exist and discovers lazily on open", async () => {
    const discover = vi.fn();
    const { rerender } = render(VaultSwitcher, {
      providers: [],
      discoveries: {},
      activeHosted: null,
      onselectlocal: vi.fn(),
      onselecthosted: vi.fn(),
      ondiscover: discover,
    });
    expect(screen.queryByRole("button")).toBeNull();
    expect(discover).not.toHaveBeenCalled();

    const selectHosted = vi.fn();
    await rerender({
      providers: [workProvider],
      discoveries: {},
      activeHosted: null,
      onselectlocal: vi.fn(),
      onselecthosted: selectHosted,
      ondiscover: discover,
    });
    expect(discover).not.toHaveBeenCalled();

    await fireEvent.click(screen.getByRole("button", { name: /Switch vault/ }));
    expect(discover).toHaveBeenCalledWith("work", false);

    await rerender({
      providers: [workProvider],
      discoveries: {
        work: {
          loading: false,
          error: "",
          code: "",
          result: {
            provider: "work",
            config_revision: configRev,
            enabled: true,
            can_create: true,
            vaults: [{ id: vaultUUID, name: "Team Vault" }],
          },
        },
      },
      activeHosted: null,
      onselectlocal: vi.fn(),
      onselecthosted: selectHosted,
      ondiscover: discover,
    });

    await fireEvent.click(screen.getByRole("button", { name: "Team Vault" }));
    expect(selectHosted).toHaveBeenCalledWith(workProvider, vaultUUID, "Team Vault");
  });
});

describe("hosted component isolation", () => {
  it("VerifiedPreview bypasses PageViewer and EmailViewer on hosted vaults", async () => {
    const requested: string[] = [];
    vi.spyOn(globalThis, "fetch").mockImplementation(async (input) => {
      const url = requestURL(input);
      requested.push(url);
      if (url === "/api/daemon/web-download") {
        return Response.json(
          { status: 422, code: "preview_unsupported", detail: "No preview." },
          { status: 422 },
        );
      }
      return Response.json({}, { status: 404 });
    });

    const source = selectedSourceFromNode(samplePDFNode, "/contract.pdf");
    render(VerifiedPreview, {
      session: "sess",
      hosted: hostedTarget,
      source,
      authorizationRevision: samplePDFNode.revision,
      onauthfailure: vi.fn(),
    });

    await waitFor(() => expect(requested).toContain("/api/daemon/web-download"));
    expect(requested.some((u) => u.includes("/api/v1/pages"))).toBe(false);
    expect(requested.some((u) => u.includes("/api/v1/email"))).toBe(false);
    expect(requested.some((u) => u.includes("/api/v1/duplicates"))).toBe(false);
    expect(requested.some((u) => u.includes("/api/v1/renditions"))).toBe(false);
    expect(screen.queryByRole("tablist")).toBeNull();
  });

  it("DocumentInspector scopes PDF metadata and versions to hosted vault with zero local calls", async () => {
    const requested: { url: string; rev: string | null }[] = [];
    vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init) => {
      const headers = new Headers(init?.headers);
      const url = requestURL(input);
      requested.push({ url, rev: headers.get("X-Docbank-Provider-Revision") });
      if (url.includes(`/hosted/work/${vaultUUID}/api/v1/versions/${versionUUID}`)) {
        return Response.json({
          id: versionUUID,
          node_id: 42,
          blob_hash: samplePDFNode.blob_hash,
          size: 128,
          mime_type: "application/pdf",
          recorded_at: "2026-10-01T00:00:00Z",
          node_revision: 3,
          introduced_operation_id: versionUUID,
          transition_kind: "content_create",
        });
      }
      if (url.includes(`/hosted/work/${vaultUUID}/api/v1/nodes/42/versions`)) {
        return Response.json({ items: [], total: 0, limit: 5, offset: 0 });
      }
      throw new Error(`Unexpected request: ${url}`);
    });

    const source = selectedSourceFromNode(samplePDFNode, "/contract.pdf");
    render(DocumentInspector, {
      hosted: hostedTarget,
      session: "sess",
      node: samplePDFNode,
      path: "/contract.pdf",
      source,
      authorizationRevision: samplePDFNode.revision,
      previewAvailable: true,
      onauthfailure: vi.fn(),
      redactionAvailable: true,
    });

    await waitFor(() =>
      expect(
        requested.some((r) => r.url.includes(`/hosted/work/${vaultUUID}/api/v1/nodes/42/versions`)),
      ).toBe(true),
    );
    expect(
      requested.some(
        (r) =>
          r.url.includes(`/hosted/work/${vaultUUID}/api/v1/versions/${versionUUID}`) &&
          r.rev === configRev,
      ),
    ).toBe(true);
    expect(requested.some((r) => r.url.includes("/provenance"))).toBe(false);
    expect(requested.some((r) => r.url.includes("/tags"))).toBe(false);
    expect(requested.some((r) => r.url.includes("/audit"))).toBe(false);
    expect(screen.queryByRole("button", { name: "Redact PDF" })).toBeNull();
    expect(screen.queryByRole("button", { name: "Move to trash" })).toBeNull();
    expect(screen.queryByText("Tags")).toBeNull();
  });

  it("DocumentReader uses OriginalPreview for hosted PDFs without mounting RedactionReview", async () => {
    const requested: string[] = [];
    vi.spyOn(globalThis, "fetch").mockImplementation(async (input) => {
      const url = requestURL(input);
      requested.push(url);
      return Response.json(
        { status: 422, code: "preview_unsupported", detail: "No preview." },
        { status: 422 },
      );
    });

    const source = selectedSourceFromNode(samplePDFNode, "/contract.pdf");
    render(DocumentReader, {
      hosted: hostedTarget,
      session: "sess",
      source,
      authorizationRevision: samplePDFNode.revision,
      node: samplePDFNode,
      onauthfailure: vi.fn(),
      onclose: vi.fn(),
      redactionAvailable: true,
    });

    await waitFor(() => expect(requested).toContain("/api/daemon/web-download"));
    expect(requested.some((u) => u.includes("/api/v1/redaction"))).toBe(false);
    expect(screen.queryByRole("button", { name: "Redact PDF" })).toBeNull();
  });

  it("VersionHistoryDrawer skips blind 5xx retry on credential_refused and hides EmailPDFButton", async () => {
    let calls = 0;
    const fetchMock = vi.spyOn(globalThis, "fetch").mockImplementation(async (input) => {
      calls++;
      const url = requestURL(input);
      if (calls === 1) {
        return Response.json(
          {
            status: 503,
            code: "credential_refused",
            detail: "The vault refused Docbank's credential; try again",
          },
          { status: 503 },
        );
      }
      expect(url).toContain(`/hosted/work/${vaultUUID}/api/v1/nodes/43/versions`);
      return Response.json({
        items: [
          {
            id: versionUUID,
            node_id: 43,
            blob_hash: sampleEmailNode.blob_hash,
            size: 128,
            mime_type: "message/rfc822",
            recorded_at: "2026-10-01T00:00:00Z",
            node_revision: 3,
            introduced_operation_id: versionUUID,
            transition_kind: "content_create",
          },
        ],
        total: 1,
        limit: 1000,
        offset: 0,
      });
    });

    render(VersionHistoryDrawer, {
      hosted: hostedTarget,
      session: "sess",
      node: sampleEmailNode,
      path: "/thread.eml",
      onclose: vi.fn(),
      onauthfailure: vi.fn(),
    });

    expect(await screen.findByText(/refused Docbank's credential/)).toBeTruthy();
    // Must not auto-retry hosted 503 credential_refused.
    expect(calls).toBe(1);
    expect(fetchMock).toHaveBeenCalledTimes(1);
  });
});

describe("hosted UploadDrawer", () => {
  it("pauses on approval_required with validated link, preserves queue across reconnect, and keeps receipts on refresh failure", async () => {
    const hash = "c".repeat(64);
    vi.spyOn(upload, "hashFile").mockImplementation(async (file, _signal, onprogress) => {
      onprogress({ processed: file.size, total: file.size });
      return hash;
    });
    const fetchSpy = vi
      .spyOn(globalThis, "fetch")
      .mockResolvedValue(new Response(null, { status: 204 }));

    let attempt = 0;
    const uploadFile = vi.fn(
      async (
        _parentID: number,
        file: File,
        expectedHash: string,
        _signal: AbortSignal,
        onprogress: (p: upload.TransferProgress) => void,
        _checkExisting?: boolean,
        hosted?: upload.HostedUploadTarget,
      ) => {
        attempt++;
        expect(hosted?.provider).toBe("work");
        expect(hosted?.vaultID).toBe(vaultUUID);
        if (attempt === 1) {
          throw new APIError(
            "Approve this computer at provider work",
            403,
            "approval_required",
            undefined,
            [],
            undefined,
            undefined,
            undefined,
            "https://app.example.org/approve/upload-1",
          );
        }
        onprogress({ processed: file.size, total: file.size });
        return {
          status: "added" as const,
          computed_hash: expectedHash,
          computed_size: file.size,
          node: {
            id: 99,
            parent_id: 1,
            name: file.name,
            kind: "file" as const,
            current_version_id: versionUUID,
            blob_hash: expectedHash,
            size: file.size,
            mime_type: "text/plain",
            revision: 1,
            created_at: "2026-10-01T00:00:00Z",
            modified_at: "2026-10-01T00:00:00Z",
          },
        };
      },
    );

    const directory: Node = {
      id: 1,
      name: "/",
      path: "/",
      kind: "dir",
      size: 0,
      revision: 1,
      created_at: "2026-10-01T00:00:00Z",
      modified_at: "2026-10-01T00:00:00Z",
    };

    const failingRefresh = vi.fn(async () => {
      throw new Error("read denied after upload");
    });

    const { rerender, container } = render(UploadDrawer, {
      session: "sess",
      hosted: hostedTarget,
      channel: { uploadFile },
      directory,
      connectionState: "connected",
      onclose: vi.fn(),
      oncomplete: failingRefresh,
      onauthfailure: vi.fn(),
    });

    const file1 = new File(["hello"], "first.txt", { type: "text/plain" });
    const file2 = new File(["world"], "second.txt", { type: "text/plain" });
    Object.defineProperty(file2, "webkitRelativePath", { value: "Sub/second.txt" });

    const input = container.querySelector<HTMLInputElement>('input[type="file"]');
    expect(input).not.toBeNull();
    await fireEvent.change(input!, { target: { files: [file1, file2] } });

    await fireEvent.click(screen.getByRole("button", { name: "Upload 2 files" }));

    // Queue pauses on first file's approval_required; second file is not attempted.
    const approvalLink = await screen.findByRole("link", { name: "Open approval page" });
    expect(approvalLink.getAttribute("href")).toBe("https://app.example.org/approve/upload-1");
    expect(approvalLink.getAttribute("target")).toBe("_blank");
    expect(approvalLink.getAttribute("rel")).toBe("noopener noreferrer");
    expect(uploadFile).toHaveBeenCalledTimes(1);

    // Simulate transient WS reconnect: drawer stays mounted and keeps both queued files.
    await rerender({
      session: "sess",
      hosted: hostedTarget,
      channel: null,
      directory,
      disabledReason: "Reconnecting upload channel",
      connectionState: "reconnecting",
      onclose: vi.fn(),
      oncomplete: failingRefresh,
      onauthfailure: vi.fn(),
    });
    expect(screen.getByText("first.txt")).toBeTruthy();
    expect(screen.getByText("Sub/second.txt")).toBeTruthy();

    // Cancel pending upload calls the daemon endpoint.
    await fireEvent.click(screen.getByRole("button", { name: "Cancel upload request" }));
    expect(fetchSpy).toHaveBeenCalledWith(
      `/api/v1/providers/work/vaults/${vaultUUID}/cancel-upload`,
      expect.objectContaining({ method: "POST" }),
    );

    // Reconnect and resume: both files upload (nested uses parent_path) and committed receipts stay even when refresh fails.
    await rerender({
      session: "sess",
      hosted: hostedTarget,
      channel: { uploadFile },
      directory,
      disabledReason: "",
      connectionState: "connected",
      onclose: vi.fn(),
      oncomplete: failingRefresh,
      onauthfailure: vi.fn(),
    });

    await fireEvent.click(screen.getByRole("button", { name: "Upload 2 files" }));
    await waitFor(() => expect(uploadFile).toHaveBeenCalledTimes(3));
    // Third call is Sub/second.txt with parent_path "/Sub" and parentID 0.
    expect(uploadFile.mock.calls[2]?.[0]).toBe(0);
    expect(uploadFile.mock.calls[2]?.[6]?.parentPath).toBe("/Sub");
    // Refresh failure shows warning without discarding the committed "Added" chips.
    expect(await screen.findByText(/folder view could not refresh/)).toBeTruthy();
    expect(screen.getAllByText("Added")).toHaveLength(2);
  });

  it("marks truncated receipts after transmission as Unconfirmed and pauses queue while preserving definite preflight failures", async () => {
    const hash = "d".repeat(64);
    vi.spyOn(upload, "hashFile").mockImplementation(async (file, _signal, onprogress) => {
      onprogress({ processed: file.size, total: file.size });
      return hash;
    });
    vi.spyOn(globalThis, "fetch").mockResolvedValue(new Response(null, { status: 204 }));

    const directory: Node = {
      id: 1,
      name: "/",
      path: "/",
      kind: "dir",
      size: 0,
      revision: 1,
      created_at: "2026-10-01T00:00:00Z",
      modified_at: "2026-10-01T00:00:00Z",
    };

    const uploadAfterTransmit = vi.fn(
      async (
        _parentID: number,
        file: File,
        _expectedHash: string,
        _signal: AbortSignal,
        onprogress: (p: upload.TransferProgress) => void,
      ) => {
        onprogress({ processed: 0, total: file.size });
        onprogress({ processed: file.size, total: file.size, submitted: true });
        throw new APIError(
          "The hosted vault returned an unreadable upload receipt",
          502,
          "vault_response_invalid",
        );
      },
    );

    const firstRender = render(UploadDrawer, {
      session: "sess",
      hosted: hostedTarget,
      channel: { uploadFile: uploadAfterTransmit },
      directory,
      connectionState: "connected",
      onclose: vi.fn(),
      oncomplete: vi.fn(async () => {}),
      onauthfailure: vi.fn(),
    });

    const input1 = firstRender.container.querySelector<HTMLInputElement>('input[type="file"]');
    expect(input1).not.toBeNull();
    await fireEvent.change(input1!, {
      target: {
        files: [
          new File(["body"], "committed.txt", { type: "text/plain" }),
          new File(["next"], "queued.txt", { type: "text/plain" }),
        ],
      },
    });
    await fireEvent.click(screen.getByRole("button", { name: "Upload 2 files" }));

    expect(await screen.findByText("Unconfirmed")).toBeTruthy();
    expect(screen.queryByText("Failed")).toBeNull();
    expect(uploadAfterTransmit).toHaveBeenCalledTimes(1);
    firstRender.unmount();

    // Definite preflight failure (before transmission begins) still reports Failed.
    const uploadPreflightFail = vi.fn(async () => {
      throw new APIError("Docbank could not reach the vault", 502, "vault_unreachable");
    });
    const secondRender = render(UploadDrawer, {
      session: "sess",
      hosted: hostedTarget,
      channel: { uploadFile: uploadPreflightFail },
      directory,
      connectionState: "connected",
      onclose: vi.fn(),
      oncomplete: vi.fn(async () => {}),
      onauthfailure: vi.fn(),
    });

    const input2 = secondRender.container.querySelector<HTMLInputElement>('input[type="file"]');
    expect(input2).not.toBeNull();
    await fireEvent.change(input2!, {
      target: { files: [new File(["body"], "preflight.txt", { type: "text/plain" })] },
    });
    await fireEvent.click(screen.getByRole("button", { name: "Upload 1 file" }));

    expect(await screen.findByText("Failed")).toBeTruthy();
    expect(screen.queryByText("Unconfirmed")).toBeNull();
    secondRender.unmount();

    // Post-transmission 500/internal (e.g., CommitUpload failure after commit) is Unconfirmed and pauses queue.
    const uploadPostCommitInternal = vi.fn(
      async (
        _parentID: number,
        file: File,
        _expectedHash: string,
        _signal: AbortSignal,
        onprogress: (p: upload.TransferProgress) => void,
      ) => {
        onprogress({ processed: 0, total: file.size });
        onprogress({ processed: file.size, total: file.size, submitted: true });
        throw new APIError(
          "upload committed, but its host reported a failure afterwards",
          500,
          "internal",
        );
      },
    );
    const thirdRender = render(UploadDrawer, {
      session: "sess",
      hosted: hostedTarget,
      channel: { uploadFile: uploadPostCommitInternal },
      directory,
      connectionState: "connected",
      onclose: vi.fn(),
      oncomplete: vi.fn(async () => {}),
      onauthfailure: vi.fn(),
    });
    const input3 = thirdRender.container.querySelector<HTMLInputElement>('input[type="file"]');
    expect(input3).not.toBeNull();
    await fireEvent.change(input3!, {
      target: {
        files: [
          new File(["body"], "maybe-committed.txt", { type: "text/plain" }),
          new File(["next"], "second.txt", { type: "text/plain" }),
        ],
      },
    });
    await fireEvent.click(screen.getByRole("button", { name: "Upload 2 files" }));
    expect(await screen.findByText("Unconfirmed")).toBeTruthy();
    expect(screen.queryByText("Failed")).toBeNull();
    expect(uploadPostCommitInternal).toHaveBeenCalledTimes(1);
    thirdRender.unmount();

    // Explicit 403 upload_refused after transmission remains a definite Failed outcome and continues queue.
    const uploadRefused = vi.fn(
      async (
        _parentID: number,
        file: File,
        _expectedHash: string,
        _signal: AbortSignal,
        onprogress: (p: upload.TransferProgress) => void,
      ) => {
        onprogress({ processed: 0, total: file.size });
        onprogress({ processed: file.size, total: file.size, submitted: true });
        throw new APIError("the upload was refused before it committed", 403, "upload_refused");
      },
    );
    const fourthRender = render(UploadDrawer, {
      session: "sess",
      hosted: hostedTarget,
      channel: { uploadFile: uploadRefused },
      directory,
      connectionState: "connected",
      onclose: vi.fn(),
      oncomplete: vi.fn(async () => {}),
      onauthfailure: vi.fn(),
    });
    const input4 = fourthRender.container.querySelector<HTMLInputElement>('input[type="file"]');
    expect(input4).not.toBeNull();
    await fireEvent.change(input4!, {
      target: {
        files: [
          new File(["a"], "refused-1.txt", { type: "text/plain" }),
          new File(["b"], "refused-2.txt", { type: "text/plain" }),
        ],
      },
    });
    await fireEvent.click(screen.getByRole("button", { name: "Upload 2 files" }));
    await waitFor(() => expect(screen.getAllByText("Failed")).toHaveLength(2));
    expect(uploadRefused).toHaveBeenCalledTimes(2);
    expect(screen.queryByText("Unconfirmed")).toBeNull();
  });
});

describe("App hosted route restoration and cross-vault isolation", () => {
  it("restores /vaults/{provider}/{vault_id} under base_path without fetching local root or tags", async () => {
    const meta = document.createElement("meta");
    meta.name = "docbank-base-path";
    meta.content = "/docs";
    document.head.append(meta);

    window.history.replaceState(
      null,
      "",
      `/docs/vaults/work/${vaultUUID}#web_session=tok1&web_upload_secret=sec1&node=99`,
    );

    const requested: string[] = [];
    vi.spyOn(globalThis, "fetch").mockImplementation(async (input) => {
      const url = requestURL(input);
      requested.push(url);
      if (url === "/docs/api/v1/providers") {
        return Response.json({ providers: [workProvider] });
      }
      if (url === "/docs/api/v1/providers/work/vaults") {
        return Response.json({
          provider: "work",
          config_revision: configRev,
          enabled: true,
          can_create: true,
          vaults: [{ id: vaultUUID, name: "Team Vault" }],
        });
      }
      if (url === `/docs/hosted/work/${vaultUUID}/api/v1/path?path=%2F`) {
        return Response.json({
          id: 1,
          name: "/",
          path: "/",
          kind: "dir",
          size: 0,
          revision: 1,
          created_at: "2026-10-01T00:00:00Z",
          modified_at: "2026-10-01T00:00:00Z",
        });
      }
      if (url.startsWith(`/docs/hosted/work/${vaultUUID}/api/v1/nodes/1/children`)) {
        return Response.json({
          directory: {
            id: 1,
            name: "/",
            path: "/",
            kind: "dir",
            size: 0,
            revision: 1,
            created_at: "2026-10-01T00:00:00Z",
            modified_at: "2026-10-01T00:00:00Z",
          },
          items: [
            {
              id: 42,
              parent_id: 1,
              name: "hosted-only.txt",
              kind: "file",
              current_version_id: versionUUID,
              blob_hash: "d".repeat(64),
              size: 12,
              mime_type: "text/plain",
              revision: 1,
              created_at: "2026-10-01T00:00:00Z",
              modified_at: "2026-10-01T00:00:00Z",
            },
          ],
          total: 1,
          limit: 1000,
          offset: 0,
        });
      }
      if (url === `/docs/hosted/work/${vaultUUID}/api/v1/nodes/42`) {
        return Response.json({
          id: 42,
          parent_id: 1,
          name: "hosted-only.txt",
          path: "/hosted-only.txt",
          kind: "file",
          current_version_id: versionUUID,
          blob_hash: "d".repeat(64),
          size: 12,
          mime_type: "text/plain",
          revision: 1,
          created_at: "2026-10-01T00:00:00Z",
          modified_at: "2026-10-01T00:00:00Z",
        });
      }
      if (url.startsWith(`/docs/hosted/work/${vaultUUID}/api/v1/nodes/42/versions`)) {
        return Response.json({ items: [], total: 0, limit: 5, offset: 0 });
      }
      if (url === "/docs/api/daemon/web-download") {
        return Response.json(
          { status: 422, code: "preview_unsupported", detail: "skip" },
          { status: 422 },
        );
      }
      if (url === "/docs/api/daemon/telemetry/events") {
        return Response.json({}, { status: 202 });
      }
      throw new Error(`Unexpected local or stray request on hosted route: ${url}`);
    });

    // Stub WebSocket so UploadReconnect stays quiet in jsdom.
    vi.stubGlobal(
      "WebSocket",
      class {
        static OPEN = 1;
        readyState = 0;
        addEventListener() {}
        removeEventListener() {}
        close() {}
      },
    );

    vi.stubGlobal("__KENN_EMBEDDED_KENN_LINKS__", true);
    render(App);

    const table = await screen.findByRole("table", { name: "Team Vault documents" });
    expect(within(table).getByText("hosted-only.txt")).toBeTruthy();
    expect(screen.queryByRole("button", { name: "Lock web session" })).toBeNull();

    // Unsupported #node fragment was stripped while preserving base_path + hosted vault path.
    expect(window.location.pathname).toBe(`/docs/vaults/work/${vaultUUID}`);
    expect(window.location.hash).toBe("");

    // Local-only workspaces and shortcuts are hidden and blocked.
    expect(screen.queryByRole("button", { name: "Photos" })).toBeNull();
    expect(screen.queryByRole("button", { name: "System" })).toBeNull();
    await fireEvent.keyDown(window, { key: "1" });
    expect(within(table).getByText("hosted-only.txt")).toBeTruthy();
    expect(window.location.pathname).toBe(`/docs/vaults/work/${vaultUUID}`);

    // Root path was fetched exactly once on boot (no duplicate root load on discovery update).
    expect(
      requested.filter((u) => u === `/docs/hosted/work/${vaultUUID}/api/v1/path?path=%2F`),
    ).toHaveLength(1);

    // Zero local root/tags/profiles/packages/bates requests occurred.
    expect(requested.some((u) => u.startsWith("/docs/api/v1/path"))).toBe(false);
    expect(requested.some((u) => u.startsWith("/docs/api/v1/tags"))).toBe(false);
    expect(requested.some((u) => u.startsWith("/docs/api/v1/processing"))).toBe(false);
    expect(requested.some((u) => u.startsWith("/docs/api/v1/packages"))).toBe(false);
    expect(requested.some((u) => u.startsWith("/docs/api/v1/bates"))).toBe(false);
    expect(requested.some((u) => u.includes("/nodes/42/tags"))).toBe(false);
  });

  it("isolates overlapping node IDs when a delayed local response resolves after switching to hosted", async () => {
    window.history.replaceState(null, "", "/#web_session=tok2&web_upload_secret=sec2");

    let resolveLocalChildren!: (resp: Response) => void;
    const delayedLocalChildren = new Promise<Response>((resolve) => {
      resolveLocalChildren = resolve;
    });

    vi.spyOn(globalThis, "fetch").mockImplementation(async (input) => {
      const url = requestURL(input);
      if (url === "/api/v1/providers") {
        return Response.json({ providers: [workProvider] });
      }
      if (url === "/api/v1/providers/work/vaults") {
        return Response.json({
          provider: "work",
          config_revision: configRev,
          enabled: true,
          can_create: false,
          vaults: [{ id: vaultUUID, name: "Team Vault" }],
        });
      }
      if (url === "/api/v1/path?path=%2F") {
        return Response.json({
          id: 1,
          name: "/",
          path: "/",
          kind: "dir",
          size: 0,
          revision: 1,
          created_at: "2026-10-01T00:00:00Z",
          modified_at: "2026-10-01T00:00:00Z",
        });
      }
      if (url.startsWith("/api/v1/nodes/1/children")) {
        return delayedLocalChildren;
      }
      if (url === `/hosted/work/${vaultUUID}/api/v1/path?path=%2F`) {
        return Response.json({
          id: 1,
          name: "/",
          path: "/",
          kind: "dir",
          size: 0,
          revision: 1,
          created_at: "2026-10-01T00:00:00Z",
          modified_at: "2026-10-01T00:00:00Z",
        });
      }
      if (url.startsWith(`/hosted/work/${vaultUUID}/api/v1/nodes/1/children`)) {
        return Response.json({
          directory: {
            id: 1,
            name: "/",
            path: "/",
            kind: "dir",
            size: 0,
            revision: 1,
            created_at: "2026-10-01T00:00:00Z",
            modified_at: "2026-10-01T00:00:00Z",
          },
          items: [
            {
              id: 42,
              parent_id: 1,
              name: "hosted-public.txt",
              kind: "file",
              current_version_id: versionUUID,
              blob_hash: "e".repeat(64),
              size: 16,
              mime_type: "text/plain",
              revision: 1,
              created_at: "2026-10-01T00:00:00Z",
              modified_at: "2026-10-01T00:00:00Z",
            },
          ],
          total: 1,
          limit: 1000,
          offset: 0,
        });
      }
      if (url === `/hosted/work/${vaultUUID}/api/v1/nodes/42`) {
        return Response.json({
          id: 42,
          parent_id: 1,
          name: "hosted-public.txt",
          path: "/hosted-public.txt",
          kind: "file",
          current_version_id: versionUUID,
          blob_hash: "e".repeat(64),
          size: 16,
          mime_type: "text/plain",
          revision: 1,
          created_at: "2026-10-01T00:00:00Z",
          modified_at: "2026-10-01T00:00:00Z",
        });
      }
      if (url.startsWith(`/hosted/work/${vaultUUID}/api/v1/nodes/42/versions`)) {
        return Response.json({ items: [], total: 0, limit: 5, offset: 0 });
      }
      if (url === "/api/daemon/web-download") {
        return Response.json(
          { status: 422, code: "preview_unsupported", detail: "skip" },
          { status: 422 },
        );
      }
      if (url === "/api/daemon/telemetry/events") {
        return Response.json({}, { status: 202 });
      }
      // Quiet responses for local startup queries.
      if (
        url.startsWith("/api/v1/tags") ||
        url.startsWith("/api/v1/queries") ||
        url.startsWith("/api/v1/processing") ||
        url.startsWith("/api/v1/packages") ||
        url.startsWith("/api/v1/bates") ||
        url.startsWith("/api/v1/photos") ||
        url.startsWith("/api/v1/audit") ||
        url.startsWith("/api/v1/vault") ||
        url.startsWith("/api/daemon/")
      ) {
        return Response.json({ items: [], total: 0 });
      }
      return Response.json({ items: [], total: 0 });
    });

    vi.spyOn(upload.VerifiedUploadChannel.prototype, "connect").mockResolvedValue();
    vi.stubGlobal(
      "ResizeObserver",
      class {
        observe() {}
        unobserve() {}
        disconnect() {}
      },
    );
    vi.stubGlobal(
      "WebSocket",
      class {
        static OPEN = 1;
        readyState = 0;
        addEventListener() {}
        removeEventListener() {}
        close() {}
      },
    );

    render(App);

    // Wait for VaultSwitcher to appear on local vault, open it, and switch to Team Vault while local children fetch is still pending.
    const switcher = await screen.findByRole("button", { name: /Switch vault/i });
    await fireEvent.click(switcher);
    const hostedButton = await screen.findByRole("button", { name: "Team Vault" });
    await fireEvent.click(hostedButton);

    const table = await screen.findByRole("table", { name: "Team Vault documents" });
    expect(within(table).getByText("hosted-public.txt")).toBeTruthy();

    // Now resolve the delayed local children response containing an overlapping node ID 42.
    resolveLocalChildren(
      Response.json({
        directory: {
          id: 1,
          name: "/",
          path: "/",
          kind: "dir",
          size: 0,
          revision: 1,
          created_at: "2026-10-01T00:00:00Z",
          modified_at: "2026-10-01T00:00:00Z",
        },
        items: [
          {
            id: 42,
            parent_id: 1,
            name: "local-secret.pdf",
            kind: "file",
            current_version_id: "44444444-4444-4444-8444-444444444444",
            blob_hash: "f".repeat(64),
            size: 512,
            mime_type: "application/pdf",
            revision: 1,
            created_at: "2026-10-01T00:00:00Z",
            modified_at: "2026-10-01T00:00:00Z",
          },
        ],
        total: 1,
        limit: 1000,
        offset: 0,
      }),
    );

    // Flush microtasks and confirm local data never appears in the hosted workspace.
    await new Promise((resolve) => setTimeout(resolve, 25));
    expect(screen.queryByText("local-secret.pdf")).toBeNull();
    expect(within(table).getByText("hosted-public.txt")).toBeTruthy();

    // Return to local, open local UploadDrawer, then simulate browser Back into hosted vault.
    await fireEvent.click(screen.getByRole("button", { name: /Switch vault/i }));
    await fireEvent.click(await screen.findByRole("button", { name: "This computer" }));
    const localTable = await screen.findByRole("table", { name: "Documents" });
    await within(localTable).findByText("local-secret.pdf");
    await fireEvent.click(screen.getByRole("button", { name: /^Add$/i }));
    await fireEvent.click(await screen.findByRole("menuitem", { name: /Upload files/i }));
    expect(await screen.findByText(/Upload to \//)).toBeTruthy();

    // Simulate browser Back to the hosted route: local UploadDrawer must close immediately.
    window.history.replaceState(null, "", `/vaults/work/${vaultUUID}`);
    window.dispatchEvent(new PopStateEvent("popstate"));
    await waitFor(() => expect(screen.queryByText(/Upload to \//)).toBeNull());
    expect(await screen.findByRole("table", { name: "Team Vault documents" })).toBeTruthy();
  });

  it("refreshes provider browser_origin when discovery returns a newer config_revision", async () => {
    window.history.replaceState(
      null,
      "",
      `/vaults/work/${vaultUUID}#web_session=tok3&web_upload_secret=sec3`,
    );
    const rev1 = "a".repeat(64);
    const rev2 = "b".repeat(64);
    let providerCalls = 0;

    vi.spyOn(globalThis, "fetch").mockImplementation(async (input) => {
      const url = requestURL(input);
      if (url === "/api/v1/providers") {
        providerCalls += 1;
        return Response.json({
          providers: [
            providerCalls === 1
              ? {
                  name: "work",
                  origin: "https://vault.example.org",
                  browser_origin: "https://old-app.example.org",
                  config_revision: rev1,
                }
              : {
                  name: "work",
                  origin: "https://vault.example.org",
                  browser_origin: "https://new-app.example.org",
                  config_revision: rev2,
                },
          ],
        });
      }
      if (url === "/api/v1/providers/work/vaults") {
        return Response.json({
          provider: "work",
          config_revision: rev2,
          enabled: true,
          can_create: false,
          vaults: [{ id: vaultUUID, name: "Team Vault" }],
        });
      }
      if (url === `/hosted/work/${vaultUUID}/api/v1/path?path=%2F`) {
        return Response.json(
          {
            status: 403,
            code: "approval_required",
            detail: "Approve access at provider work.",
            approval_url: "https://new-app.example.org/approve/fresh",
          },
          { status: 403 },
        );
      }
      if (url === "/api/daemon/telemetry/events") {
        return Response.json({}, { status: 202 });
      }
      throw new Error(`Unexpected request: ${url}`);
    });

    vi.stubGlobal(
      "WebSocket",
      class {
        static OPEN = 1;
        readyState = 0;
        addEventListener() {}
        removeEventListener() {}
        close() {}
      },
    );

    render(App);

    const approvalLink = await screen.findByRole("link", { name: "Open approval page" });
    expect(approvalLink.getAttribute("href")).toBe("https://new-app.example.org/approve/fresh");
    expect(providerCalls).toBe(2);
  });

  it("shows Invalid providers.toml with Retry on local route and recovers when providers.toml is fixed", async () => {
    window.history.replaceState(null, "", "/#web_session=tok4&web_upload_secret=sec4");
    let providerCalls = 0;

    vi.spyOn(globalThis, "fetch").mockImplementation(async (input) => {
      const url = requestURL(input);
      if (url === "/api/v1/providers") {
        providerCalls += 1;
        if (providerCalls === 1) {
          return Response.json(
            {
              status: 503,
              code: "provider_config_invalid",
              detail: "providers.toml contains invalid syntax",
            },
            { status: 503 },
          );
        }
        return Response.json({ providers: [workProvider] });
      }
      if (url === "/api/v1/path?path=%2F") {
        return Response.json({
          id: 1,
          name: "/",
          path: "/",
          kind: "dir",
          size: 0,
          revision: 1,
          created_at: "2026-10-01T00:00:00Z",
          modified_at: "2026-10-01T00:00:00Z",
        });
      }
      if (url.startsWith("/api/v1/nodes/1/children")) {
        return Response.json({
          directory: {
            id: 1,
            name: "/",
            path: "/",
            kind: "dir",
            size: 0,
            revision: 1,
            created_at: "2026-10-01T00:00:00Z",
            modified_at: "2026-10-01T00:00:00Z",
          },
          items: [],
          total: 0,
          limit: 1000,
          offset: 0,
        });
      }
      return Response.json({ items: [], total: 0 });
    });

    vi.stubGlobal(
      "ResizeObserver",
      class {
        observe() {}
        unobserve() {}
        disconnect() {}
      },
    );
    vi.stubGlobal(
      "WebSocket",
      class {
        static OPEN = 1;
        readyState = 0;
        addEventListener() {}
        removeEventListener() {}
        close() {}
      },
    );

    render(App);

    const alert = await screen.findByRole("alert");
    expect(within(alert).getByText("Invalid providers.toml")).toBeTruthy();
    expect(within(alert).getByText("providers.toml contains invalid syntax")).toBeTruthy();

    await fireEvent.click(within(alert).getByRole("button", { name: "Retry" }));
    expect(await screen.findByRole("button", { name: /Switch vault/i })).toBeTruthy();
    expect(screen.queryByText("Invalid providers.toml")).toBeNull();
    expect(providerCalls).toBe(2);
  });

  it("preserves local ExportSession across hosted vault switches while hiding ExportDrawer", async () => {
    window.history.replaceState(null, "", "/#web_session=tok5&web_upload_secret=sec5");
    const disposeSpy = vi.spyOn(ExportSession.prototype, "dispose");
    const closeSpy = vi.spyOn(ExportSession.prototype, "close");

    vi.spyOn(globalThis, "fetch").mockImplementation(async (input) => {
      const url = requestURL(input);
      if (url === "/api/v1/providers") {
        return Response.json({ providers: [workProvider] });
      }
      if (url === "/api/v1/providers/work/vaults") {
        return Response.json({
          provider: "work",
          config_revision: configRev,
          enabled: true,
          can_create: false,
          vaults: [{ id: vaultUUID, name: "Team Vault" }],
        });
      }
      if (
        url === "/api/v1/path?path=%2F" ||
        url === `/hosted/work/${vaultUUID}/api/v1/path?path=%2F`
      ) {
        return Response.json({
          id: 1,
          name: "/",
          path: "/",
          kind: "dir",
          size: 0,
          revision: 1,
          created_at: "2026-10-01T00:00:00Z",
          modified_at: "2026-10-01T00:00:00Z",
        });
      }
      if (url.startsWith("/api/v1/nodes/1/children")) {
        return Response.json({
          directory: {
            id: 1,
            name: "/",
            path: "/",
            kind: "dir",
            size: 0,
            revision: 1,
            created_at: "2026-10-01T00:00:00Z",
            modified_at: "2026-10-01T00:00:00Z",
          },
          items: [
            {
              id: 10,
              parent_id: 1,
              name: "local.txt",
              kind: "file",
              current_version_id: versionUUID,
              blob_hash: "a".repeat(64),
              size: 12,
              mime_type: "text/plain",
              revision: 1,
              created_at: "2026-10-01T00:00:00Z",
              modified_at: "2026-10-01T00:00:00Z",
            },
          ],
          total: 1,
          limit: 1000,
          offset: 0,
        });
      }
      if (url.startsWith(`/hosted/work/${vaultUUID}/api/v1/nodes/1/children`)) {
        return Response.json({
          directory: {
            id: 1,
            name: "/",
            path: "/",
            kind: "dir",
            size: 0,
            revision: 1,
            created_at: "2026-10-01T00:00:00Z",
            modified_at: "2026-10-01T00:00:00Z",
          },
          items: [],
          total: 0,
          limit: 1000,
          offset: 0,
        });
      }
      if (url === "/api/daemon/web-download") {
        return Response.json(
          { status: 422, code: "preview_unsupported", detail: "skip" },
          { status: 422 },
        );
      }
      return Response.json({ items: [], total: 0 });
    });

    vi.stubGlobal(
      "ResizeObserver",
      class {
        observe() {}
        unobserve() {}
        disconnect() {}
      },
    );
    vi.stubGlobal(
      "WebSocket",
      class {
        static OPEN = 1;
        readyState = 0;
        addEventListener() {}
        removeEventListener() {}
        close() {}
      },
    );

    render(App);

    const localTable = await screen.findByRole("table", { name: "Documents" });
    await within(localTable).findByText("local.txt");

    // Open local Export drawer.
    await fireEvent.click(screen.getByRole("button", { name: /^Export$/i }));
    await fireEvent.click(await screen.findByRole("menuitem", { name: /Download files/i }));
    expect(await screen.findByRole("dialog", { name: "Verified export" })).toBeTruthy();

    // Switch to hosted vault: ExportDrawer hides via open=false without disposing ExportSession.
    await fireEvent.click(await screen.findByRole("button", { name: /Switch vault/i }));
    await fireEvent.click(await screen.findByRole("button", { name: "Team Vault" }));
    await screen.findByText("This vault is empty");
    expect(screen.queryByRole("dialog", { name: "Verified export" })).toBeNull();
    expect(closeSpy).toHaveBeenCalled();
    expect(disposeSpy).not.toHaveBeenCalled();

    // Return to local vault: same ExportSession instance survives without disposal.
    await fireEvent.click(screen.getByRole("button", { name: /Switch vault/i }));
    await fireEvent.click(await screen.findByRole("button", { name: "This computer" }));
    await screen.findByRole("table", { name: "Documents" });
    expect(disposeSpy).not.toHaveBeenCalled();
  });

  it("opens the vault switcher and discovers the requested hosted_provider from launch fragment", async () => {
    window.history.replaceState(
      null,
      "",
      "/#web_session=tok6&web_upload_secret=sec6&hosted_provider=work",
    );

    vi.spyOn(globalThis, "fetch").mockImplementation(async (input) => {
      const url = requestURL(input);
      if (url === "/api/v1/providers") {
        return Response.json({ providers: [workProvider] });
      }
      if (url === "/api/v1/providers/work/vaults") {
        return Response.json({
          provider: "work",
          config_revision: configRev,
          enabled: true,
          can_create: true,
          vaults: [
            { id: vaultUUID, name: "Team Vault" },
            { id: "99999999-9999-4999-8999-999999999999", name: "Archive" },
          ],
        });
      }
      if (url === "/api/v1/path?path=%2F") {
        return Response.json({
          id: 1,
          name: "/",
          path: "/",
          kind: "dir",
          size: 0,
          revision: 1,
          created_at: "2026-10-01T00:00:00Z",
          modified_at: "2026-10-01T00:00:00Z",
        });
      }
      if (url.startsWith("/api/v1/nodes/1/children")) {
        return Response.json({
          directory: {
            id: 1,
            name: "/",
            path: "/",
            kind: "dir",
            size: 0,
            revision: 1,
            created_at: "2026-10-01T00:00:00Z",
            modified_at: "2026-10-01T00:00:00Z",
          },
          items: [],
          total: 0,
          limit: 1000,
          offset: 0,
        });
      }
      return Response.json({ items: [], total: 0 });
    });

    vi.stubGlobal(
      "ResizeObserver",
      class {
        observe() {}
        unobserve() {}
        disconnect() {}
      },
    );
    vi.stubGlobal(
      "WebSocket",
      class {
        static OPEN = 1;
        readyState = 0;
        addEventListener() {}
        removeEventListener() {}
        close() {}
      },
    );

    render(App);

    // Switcher opens automatically and displays discovered vaults for "work".
    expect(await screen.findByRole("region", { name: "Available vaults" })).toBeTruthy();
    expect(await screen.findByRole("button", { name: "Team Vault" })).toBeTruthy();
    expect(await screen.findByRole("button", { name: "Archive" })).toBeTruthy();
    // hosted_provider fragment was consumed and removed from the URL.
    expect(window.location.hash).toBe("");
  });
});

describe("HostedVaultWorkspace regressions", () => {
  const rootDir: Node = {
    id: 1,
    name: "/",
    path: "/",
    kind: "dir",
    size: 0,
    revision: 1,
    created_at: "2026-10-01T00:00:00Z",
    modified_at: "2026-10-01T00:00:00Z",
  };
  const subDir: Node = {
    id: 2,
    parent_id: 1,
    name: "Reports",
    path: "/Reports",
    kind: "dir",
    size: 0,
    revision: 1,
    created_at: "2026-10-01T00:00:00Z",
    modified_at: "2026-10-01T00:00:00Z",
  };
  const leafFile: Node = {
    id: 3,
    parent_id: 2,
    name: "q4.txt",
    path: "/Reports/q4.txt",
    kind: "file",
    current_version_id: versionUUID,
    blob_hash: "c".repeat(64),
    size: 10,
    mime_type: "text/plain",
    revision: 2,
    created_at: "2026-10-01T00:00:00Z",
    modified_at: "2026-10-01T00:00:00Z",
  };
  const rootFile: Node = {
    id: 4,
    parent_id: 1,
    name: "readme.txt",
    path: "/readme.txt",
    kind: "file",
    current_version_id: versionUUID,
    blob_hash: "d".repeat(64),
    size: 10,
    mime_type: "text/plain",
    revision: 1,
    created_at: "2026-10-01T00:00:00Z",
    modified_at: "2026-10-01T00:00:00Z",
  };

  function mockWorkspaceFetch(
    overrides?: (url: string, init?: RequestInit) => Response | Promise<Response> | null,
  ) {
    const calls: string[] = [];
    vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init) => {
      const url = requestURL(input);
      calls.push(url);
      if (overrides) {
        const custom = overrides(url, init);
        if (custom) return custom;
      }
      if (url.endsWith("/api/v1/path?path=%2F")) return Response.json(rootDir);
      if (url.endsWith("/api/v1/path?path=%2FReports")) return Response.json(subDir);
      if (url.includes("/api/v1/nodes/1/children")) {
        return Response.json({
          directory: rootDir,
          items: [subDir, rootFile],
          total: 2,
          limit: 1000,
          offset: 0,
        });
      }
      if (url.includes("/api/v1/nodes/2/children")) {
        return Response.json({
          directory: subDir,
          items: [leafFile],
          total: 1,
          limit: 1000,
          offset: 0,
        });
      }
      if (url.endsWith("/api/v1/nodes/2")) return Response.json(subDir);
      if (url.endsWith("/api/v1/nodes/3")) return Response.json(leafFile);
      if (url.endsWith("/api/v1/nodes/4")) return Response.json(rootFile);
      if (url.endsWith("/api/v1/nodes/3/verify")) {
        return Response.json({ verified: true, version_id: versionUUID });
      }
      if (url.includes("/versions")) {
        return Response.json({ items: [], total: 0, limit: 5, offset: 0 });
      }
      if (url.endsWith("/api/daemon/web-download")) {
        return Response.json(
          { status: 422, code: "preview_unsupported", detail: "skip" },
          { status: 422 },
        );
      }
      throw new Error(`Unexpected fetch: ${url}`);
    });
    return calls;
  }

  it("keeps open subfolder and verify badge on re-discovery prop updates and hides Back after breadcrumb to root", async () => {
    let loadDetails!: (response: Response) => void;
    const calls = mockWorkspaceFetch((url) =>
      url.endsWith("/api/v1/nodes/3")
        ? new Promise<Response>((resolve) => (loadDetails = resolve))
        : null,
    );
    const { rerender } = render(HostedVaultWorkspace, {
      session: "sess",
      vault: hostedTarget,
      uploadChannel: null,
      uploadConnectionState: "connected",
      onopennav: vi.fn(),
      onreconnectupload: vi.fn(),
      onauthfailure: vi.fn(),
      onbacktolocal: vi.fn(),
      onrefreshvaults: vi.fn(),
    });

    const table = await screen.findByRole("table", { name: "Team Vault documents" });
    expect(calls.filter((u) => u.endsWith("/api/v1/path?path=%2F"))).toHaveLength(1);

    // Open Reports subfolder and verify q4.txt.
    await fireEvent.dblClick(within(table).getByText("Reports"));
    expect(await within(table).findByText("q4.txt")).toBeTruthy();
    await fireEvent.click(screen.getByRole("button", { name: "Verify" }));
    expect(await screen.findByText("Integrity verified")).toBeTruthy();

    // Simulate re-discovery creating a new vault prop object with same identity/revision.
    await rerender({
      session: "sess",
      vault: { ...hostedTarget },
      uploadChannel: null,
      uploadConnectionState: "connected",
      onopennav: vi.fn(),
      onreconnectupload: vi.fn(),
      onauthfailure: vi.fn(),
      onbacktolocal: vi.fn(),
      onrefreshvaults: vi.fn(),
    });
    await new Promise((resolve) => setTimeout(resolve, 25));
    expect(within(table).getByText("q4.txt")).toBeTruthy();
    expect(screen.getByText("Integrity verified")).toBeTruthy();
    expect(calls.filter((u) => u.endsWith("/api/v1/path?path=%2F"))).toHaveLength(1);

    // Details arriving late show a replaced file, which nobody has verified.
    loadDetails(
      Response.json({
        ...leafFile,
        current_version_id: "22222222-2222-4222-8222-222222222222",
        revision: 3,
      }),
    );
    await waitFor(() => expect(screen.queryByText("Integrity verified")).toBeNull());

    // Jump back to root via breadcrumb: Back button disappears cleanly (no stale stack).
    await fireEvent.click(screen.getByRole("button", { name: "Team Vault" }));
    expect(await within(table).findByText("readme.txt")).toBeTruthy();
    expect(screen.queryByRole("button", { name: "Go back" })).toBeNull();
  });

  it("keeps server relevance order on search, refreshes activeQuery, and cancels pending first search on clear", async () => {
    let resolveDelayedSearch!: (resp: Response) => void;
    let searchCount = 0;
    const calls = mockWorkspaceFetch((url) => {
      if (url.includes("/api/v1/search?")) {
        searchCount += 1;
        if (searchCount === 1) {
          return new Promise<Response>((resolve) => {
            resolveDelayedSearch = resolve;
          });
        }
        return Response.json({
          query: "aurora",
          truncated: false,
          hits: [
            {
              node: { ...rootFile, id: 10, name: "zebra.txt" },
              path: "/zebra.txt",
              match: "name",
            },
            {
              node: { ...rootFile, id: 11, name: "alpha.txt" },
              path: "/alpha.txt",
              match: "name",
            },
          ],
        });
      }
      return null;
    });

    render(HostedVaultWorkspace, {
      session: "sess",
      vault: hostedTarget,
      uploadChannel: null,
      uploadConnectionState: "connected",
      onopennav: vi.fn(),
      onreconnectupload: vi.fn(),
      onauthfailure: vi.fn(),
      onbacktolocal: vi.fn(),
      onrefreshvaults: vi.fn(),
    });

    const table = await screen.findByRole("table", { name: "Team Vault documents" });
    await within(table).findByText("readme.txt");

    // 1. Start first search, then clear while still pending -> delayed response must not overwrite folder.
    const searchInput = screen.getByRole("searchbox");
    await fireEvent.input(searchInput, { target: { value: "slow" } });
    await fireEvent.submit(searchInput.closest("form")!);
    await waitFor(() => expect(searchCount).toBe(1));

    await fireEvent.click(screen.getByRole("button", { name: "Clear search" }));
    resolveDelayedSearch(
      Response.json({
        query: "slow",
        truncated: false,
        hits: [{ node: { ...rootFile, id: 99, name: "stale-hit.txt" }, path: "/stale-hit.txt" }],
      }),
    );
    await new Promise((resolve) => setTimeout(resolve, 25));
    expect(screen.queryByText("stale-hit.txt")).toBeNull();
    expect(within(table).getByText("readme.txt")).toBeTruthy();

    // 2. Run second search -> rows stay in server relevance order (zebra before alpha).
    await fireEvent.input(searchInput, { target: { value: "aurora" } });
    await fireEvent.submit(searchInput.closest("form")!);
    await within(table).findByText("zebra.txt");
    const rowTexts = within(table)
      .getAllByRole("row")
      .slice(1)
      .map((row) => row.textContent ?? "");
    expect(rowTexts[0]).toContain("zebra.txt");
    expect(rowTexts[1]).toContain("alpha.txt");

    // 3. Edit unsent box text to empty, click Refresh -> reruns activeQuery ("aurora"), not empty.
    await fireEvent.input(searchInput, { target: { value: "" } });
    await fireEvent.click(screen.getByRole("button", { name: "Refresh folder" }));
    await waitFor(() =>
      expect(calls.filter((u) => u.includes("/api/v1/search?q=aurora"))).toHaveLength(2),
    );
  });

  it("suppresses global Enter on buttons, avoids double row activation, and routes discovery retry to onrefreshvaults", async () => {
    const calls = mockWorkspaceFetch();
    const refreshVaults = vi.fn();
    const { rerender } = render(HostedVaultWorkspace, {
      session: "sess",
      vault: hostedTarget,
      discoveryBlocking: { code: "sign_in_required", detail: "Sign in to work first." },
      uploadChannel: null,
      uploadConnectionState: "connected",
      onopennav: vi.fn(),
      onreconnectupload: vi.fn(),
      onauthfailure: vi.fn(),
      onbacktolocal: vi.fn(),
      onrefreshvaults: refreshVaults,
    });

    // Retry while discoveryBlocking is active invokes onrefreshvaults (not loadRoot).
    await fireEvent.click(await screen.findByRole("button", { name: "Try again" }));
    expect(refreshVaults).toHaveBeenCalledTimes(1);
    expect(calls).toHaveLength(0);

    // Clear discoveryBlocking -> loads root once.
    await rerender({
      session: "sess",
      vault: hostedTarget,
      discoveryBlocking: null,
      uploadChannel: null,
      uploadConnectionState: "connected",
      onopennav: vi.fn(),
      onreconnectupload: vi.fn(),
      onauthfailure: vi.fn(),
      onbacktolocal: vi.fn(),
      onrefreshvaults: refreshVaults,
    });

    const table = await screen.findByRole("table", { name: "Team Vault documents" });
    await within(table).findByText("readme.txt");

    // Select readme.txt, then press Enter while focused on Refresh button -> must NOT open reader.
    await fireEvent.click(within(table).getByText("readme.txt"));
    const refreshBtn = screen.getByRole("button", { name: "Refresh folder" });
    refreshBtn.focus();
    await fireEvent.keyDown(refreshBtn, { key: "Enter" });
    expect(screen.queryByRole("dialog")).toBeNull();

    // Focus Reports folder row (while readme.txt is selected) and press Enter -> opens Reports, not readme.txt.
    const reportsRow = within(table).getByText("Reports").closest("tr")!;
    reportsRow.focus();
    await fireEvent.keyDown(reportsRow, { key: "Enter" });
    expect(await within(table).findByText("q4.txt")).toBeTruthy();
    expect(screen.queryByRole("dialog")).toBeNull();
  });

  it("routes blocking hosted errors from Verify into HostedVaultState with validated approval link", async () => {
    mockWorkspaceFetch((url) => {
      if (url.endsWith("/api/v1/nodes/4/verify")) {
        return Response.json(
          {
            status: 403,
            code: "approval_required",
            detail: "Approve access at provider work.",
            approval_url: "https://app.example.org/approve/verify-1",
          },
          { status: 403 },
        );
      }
      return null;
    });

    render(HostedVaultWorkspace, {
      session: "sess",
      vault: hostedTarget,
      uploadChannel: null,
      uploadConnectionState: "connected",
      onopennav: vi.fn(),
      onreconnectupload: vi.fn(),
      onauthfailure: vi.fn(),
      onbacktolocal: vi.fn(),
      onrefreshvaults: vi.fn(),
    });

    const table = await screen.findByRole("table", { name: "Team Vault documents" });
    await fireEvent.click(await within(table).findByText("readme.txt"));
    await fireEvent.click(await screen.findByRole("button", { name: "Verify" }));

    const approvalLink = await screen.findByRole("link", { name: "Open approval page" });
    expect(approvalLink.getAttribute("href")).toBe("https://app.example.org/approve/verify-1");
    expect(screen.getByRole("button", { name: "Check approval" })).toBeTruthy();
  });

  it("routes approval_required from preview, download, and version history to HostedVaultState while keeping ordinary errors inline", async () => {
    // 1. Preview receives approval_required -> transitions workspace to HostedVaultState.
    mockWorkspaceFetch((url) => {
      if (url.endsWith("/api/daemon/web-download")) {
        return Response.json(
          {
            status: 403,
            code: "approval_required",
            detail: "Approve access at provider work.",
            approval_url: "https://app.example.org/approve/preview-1",
          },
          { status: 403 },
        );
      }
      return null;
    });
    const previewRender = render(HostedVaultWorkspace, {
      session: "sess",
      vault: hostedTarget,
      uploadChannel: null,
      uploadConnectionState: "connected",
      onopennav: vi.fn(),
      onreconnectupload: vi.fn(),
      onauthfailure: vi.fn(),
      onbacktolocal: vi.fn(),
      onrefreshvaults: vi.fn(),
    });
    const previewTable = await screen.findByRole("table", { name: "Team Vault documents" });
    await fireEvent.click(await within(previewTable).findByText("readme.txt"));
    const previewLink = await screen.findByRole("link", { name: "Open approval page" });
    expect(previewLink.getAttribute("href")).toBe("https://app.example.org/approve/preview-1");
    expect(screen.getByRole("button", { name: "Check approval" })).toBeTruthy();
    previewRender.unmount();

    // 2. Ordinary preview_unsupported stays inline, then Download approval_required opens HostedVaultState.
    let downloadRequests = 0;
    mockWorkspaceFetch((url) => {
      if (url.endsWith("/api/daemon/web-download")) {
        downloadRequests += 1;
        if (downloadRequests === 1) {
          return Response.json(
            { status: 422, code: "preview_unsupported", detail: "No inline preview." },
            { status: 422 },
          );
        }
        return Response.json(
          {
            status: 403,
            code: "approval_required",
            detail: "Approve access at provider work.",
            approval_url: "https://app.example.org/approve/download-1",
          },
          { status: 403 },
        );
      }
      return null;
    });
    const downloadRender = render(HostedVaultWorkspace, {
      session: "sess",
      vault: hostedTarget,
      uploadChannel: null,
      uploadConnectionState: "connected",
      onopennav: vi.fn(),
      onreconnectupload: vi.fn(),
      onauthfailure: vi.fn(),
      onbacktolocal: vi.fn(),
      onrefreshvaults: vi.fn(),
    });
    const dlTable = await screen.findByRole("table", { name: "Team Vault documents" });
    await fireEvent.click(await within(dlTable).findByText("readme.txt"));
    expect(await screen.findByText("No inline preview.")).toBeTruthy();
    await fireEvent.click(screen.getByRole("button", { name: "Download" }));
    const dlLink = await screen.findByRole("link", { name: "Open approval page" });
    expect(dlLink.getAttribute("href")).toBe("https://app.example.org/approve/download-1");
    expect(screen.getByRole("button", { name: "Check approval" })).toBeTruthy();
    downloadRender.unmount();

    // 3. Version history drawer receiving approval_required closes drawer and opens HostedVaultState.
    mockWorkspaceFetch((url) => {
      if (url.includes("/api/v1/nodes/4/versions?limit=1000")) {
        return Response.json(
          {
            status: 403,
            code: "approval_required",
            detail: "Approve access at provider work.",
            approval_url: "https://app.example.org/approve/versions-1",
          },
          { status: 403 },
        );
      }
      return null;
    });
    render(HostedVaultWorkspace, {
      session: "sess",
      vault: hostedTarget,
      uploadChannel: null,
      uploadConnectionState: "connected",
      onopennav: vi.fn(),
      onreconnectupload: vi.fn(),
      onauthfailure: vi.fn(),
      onbacktolocal: vi.fn(),
      onrefreshvaults: vi.fn(),
    });
    const verTable = await screen.findByRole("table", { name: "Team Vault documents" });
    await fireEvent.click(await within(verTable).findByText("readme.txt"));
    await fireEvent.click(await screen.findByRole("button", { name: "All versions" }));
    const verLink = await screen.findByRole("link", { name: "Open approval page" });
    expect(verLink.getAttribute("href")).toBe("https://app.example.org/approve/versions-1");
    expect(screen.getByRole("button", { name: "Check approval" })).toBeTruthy();
    expect(screen.queryByRole("dialog", { name: /Version history/i })).toBeNull();
  });
});

describe("VerifiedUploadChannel hosted progress and flow control", () => {
  const testToken = "browser-session";
  const testUploadSecret = "AQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQE";

  it("keeps waiting past 60s after browser submission while hosted upload_progress advances", async () => {
    const socket = new DaemonSocket();
    const onfailure = vi.fn();
    let sawEnd: (() => void) | undefined;
    const ended = new Promise<void>((resolve) => {
      sawEnd = resolve;
    });
    socket.onend = () => sawEnd?.();

    const channel = new upload.VerifiedUploadChannel(
      { token: testToken, uploadSecret: testUploadSecret },
      () => socket as unknown as WebSocket,
      onfailure,
    );
    await channel.connect();
    vi.useFakeTimers();

    const size = 400 * 1024;
    const file = new File([new Uint8Array(size)], "slow-hosted.bin", {
      type: "application/octet-stream",
    });
    const hash = "c".repeat(64);
    const updates: upload.TransferProgress[] = [];

    const pending = channel.uploadFile(
      1,
      file,
      hash,
      new AbortController().signal,
      (p) => updates.push(p),
      false,
      {
        provider: "work",
        vaultID: vaultUUID,
        configRevision: configRev,
      },
    );

    await ended;
    expect(socket.frames.filter((f) => typeof f !== "string")).toHaveLength(2);

    // 90 seconds of steady upstream forwarding after browser submission (> 60s timeout),
    // with the final upload_progress and receipt arriving back-to-back in the same turn.
    for (const forwarded of [128 * 1024, 256 * 1024]) {
      await vi.advanceTimersByTimeAsync(30_000);
      socket.emit({
        type: "upload_progress",
        request_id: socket.requestID,
        verified_size: forwarded,
      });
      await vi.advanceTimersByTimeAsync(0);
    }

    await vi.advanceTimersByTimeAsync(30_000);
    socket.emit({
      type: "upload_progress",
      request_id: socket.requestID,
      verified_size: size,
    });
    socket.emit({
      type: "receipt",
      request_id: socket.requestID,
      receipt: {
        status: "added",
        computed_hash: hash,
        computed_size: size,
        node: {
          id: 99,
          parent_id: 1,
          name: "slow-hosted.bin",
          kind: "file",
          blob_hash: hash,
          size,
          revision: 1,
          created_at: "2026-10-01T00:00:00Z",
          modified_at: "2026-10-01T00:00:00Z",
        },
      },
    });

    const receipt = await pending;
    expect(receipt.status).toBe("added");
    expect(receipt.node.id).toBe(99);
    expect(onfailure).not.toHaveBeenCalled();
    expect(socket.closed).toBe(false);
    expect(updates).toContainEqual({ processed: 128 * 1024, total: size, submitted: true });
    expect(updates).toContainEqual({ processed: 256 * 1024, total: size, submitted: true });
    expect(updates).toContainEqual({ processed: size, total: size, submitted: true });
  });

  it("times out stalled hosted uploads and rejects non-advancing upload_progress", async () => {
    const stalledSocket = new DaemonSocket();
    const stalledFailure = vi.fn();
    let sawEnd: (() => void) | undefined;
    const ended = new Promise<void>((resolve) => {
      sawEnd = resolve;
    });
    stalledSocket.onend = () => sawEnd?.();

    const stalledChannel = new upload.VerifiedUploadChannel(
      { token: testToken, uploadSecret: testUploadSecret },
      () => stalledSocket as unknown as WebSocket,
      stalledFailure,
    );
    await stalledChannel.connect();
    vi.useFakeTimers();

    const size = 300 * 1024;
    const file = new File([new Uint8Array(size)], "stalled.bin", {
      type: "application/octet-stream",
    });
    const stalledPending = stalledChannel.uploadFile(
      1,
      file,
      "d".repeat(64),
      new AbortController().signal,
      () => {},
      false,
      { provider: "work", vaultID: vaultUUID, configRevision: configRev },
    );
    const stalledReject = expect(stalledPending).rejects.toBeInstanceOf(upload.UploadChannelError);

    await ended;
    await vi.advanceTimersByTimeAsync(30_000);
    stalledSocket.emit({
      type: "upload_progress",
      request_id: stalledSocket.requestID,
      verified_size: 128 * 1024,
    });
    await vi.advanceTimersByTimeAsync(0);
    // Stall for a full 60s after the last progress frame.
    await vi.advanceTimersByTimeAsync(60_000);
    await stalledReject;
    expect(stalledSocket.closed).toBe(true);
    expect(stalledFailure).toHaveBeenCalledTimes(1);

    // Non-advancing upload_progress fails immediately as a protocol error.
    vi.useRealTimers();
    const badSocket = new DaemonSocket();
    const badFailure = vi.fn();
    let sawBadEnd: (() => void) | undefined;
    const badEnded = new Promise<void>((resolve) => {
      sawBadEnd = resolve;
    });
    badSocket.onend = () => sawBadEnd?.();
    const badChannel = new upload.VerifiedUploadChannel(
      { token: testToken, uploadSecret: testUploadSecret },
      () => badSocket as unknown as WebSocket,
      badFailure,
    );
    await badChannel.connect();
    const badPending = badChannel.uploadFile(
      1,
      file,
      "e".repeat(64),
      new AbortController().signal,
      () => {},
      false,
      { provider: "work", vaultID: vaultUUID, configRevision: configRev },
    );
    const badReject = expect(badPending).rejects.toBeInstanceOf(upload.UploadChannelError);
    await badEnded;
    badSocket.emit({
      type: "upload_progress",
      request_id: badSocket.requestID,
      verified_size: 128 * 1024,
    });
    await Promise.resolve();
    await Promise.resolve();
    badSocket.emit({
      type: "upload_progress",
      request_id: badSocket.requestID,
      verified_size: 128 * 1024,
    });
    await badReject;
    expect(badSocket.closed).toBe(true);
    expect(badFailure).toHaveBeenCalledTimes(1);
  });

  it("bounds hosted in-flight chunks to 512 KiB and cancels cleanly under backpressure", async () => {
    const socket = new DaemonSocket();
    const onfailure = vi.fn();
    let binaryCount = 0;
    let notifyBinary: (() => void) | undefined;
    const waitForBinaryCount = (target: number): Promise<void> =>
      new Promise((resolve) => {
        if (binaryCount >= target) {
          resolve();
          return;
        }
        notifyBinary = () => {
          if (binaryCount >= target) {
            notifyBinary = undefined;
            resolve();
          }
        };
      });
    socket.onbinary = () => {
      binaryCount += 1;
      notifyBinary?.();
    };
    socket.cancelAcknowledgment = false;
    socket.oncancel = () => {
      // Emit one in-flight progress frame ahead of the 499 canceled ack.
      socket.emit({
        type: "upload_progress",
        request_id: socket.requestID,
        verified_size: 384 * 1024,
      });
      socket.emit({
        type: "error",
        request_id: socket.requestID,
        status: 499,
        code: "canceled",
      });
    };

    const channel = new upload.VerifiedUploadChannel(
      { token: testToken, uploadSecret: testUploadSecret },
      () => socket as unknown as WebSocket,
      onfailure,
    );
    await channel.connect();

    const file = new File([new Uint8Array(1024 * 1024)], "one-mib.bin", {
      type: "application/octet-stream",
    });
    const controller = new AbortController();
    const pending = channel.uploadFile(
      1,
      file,
      "f".repeat(64),
      controller.signal,
      () => {},
      false,
      { provider: "work", vaultID: vaultUUID, configRevision: configRev },
    );

    // Wait for the initial 2-chunk window (512 KiB) and verify chunk 3 is withheld.
    await waitForBinaryCount(2);
    await new Promise((resolve) => setTimeout(resolve, 25));
    expect(binaryCount).toBe(2);

    // Acknowledging 256 KiB opens credit for exactly one more 256 KiB chunk.
    const thirdSent = waitForBinaryCount(3);
    socket.emit({
      type: "upload_progress",
      request_id: socket.requestID,
      verified_size: 256 * 1024,
    });
    await thirdSent;
    await new Promise((resolve) => setTimeout(resolve, 25));
    expect(binaryCount).toBe(3);

    // Aborting while paused on flow-control credit sends cancel and keeps the socket open.
    controller.abort();
    await expect(pending).rejects.toMatchObject({ name: "AbortError" });
    expect(
      socket.frames.some(
        (frame) =>
          typeof frame === "string" && (JSON.parse(frame) as { type?: string }).type === "cancel",
      ),
    ).toBe(true);
    expect(onfailure).not.toHaveBeenCalled();
    expect(socket.closed).toBe(false);
  });
});
