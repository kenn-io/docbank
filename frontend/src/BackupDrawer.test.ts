import { afterEach, describe, expect, it, vi } from "vite-plus/test";
import { cleanup, fireEvent, render, screen } from "@testing-library/svelte";
import BackupDrawer from "./BackupDrawer.svelte";

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

describe("backup snapshots drawer", () => {
  it("shows configured recovery points newest first without claiming verification", async () => {
    vi.spyOn(globalThis, "fetch").mockResolvedValueOnce(
      new Response(
        JSON.stringify({
          repository: {
            id: "11111111-1111-4111-8111-111111111111",
            path: "/var/backups/docbank",
          },
          items: [
            {
              id: "01JOLD",
              created_at: "2026-07-20T12:00:00Z",
              tag: "",
              metadata_format: "docbank-jsonl-v1",
              nodes: 12,
              files: 10,
              blobs: 10,
              blob_bytes: 4096,
              packs_added: 1,
              bytes_added: 2048,
              duration_seconds: 1.2,
            },
            {
              id: "01JNEW",
              parent_id: "01JOLD",
              created_at: "2026-07-27T12:00:00Z",
              tag: "weekly",
              metadata_format: "docbank-jsonl-v1",
              nodes: 14,
              files: 12,
              blobs: 12,
              blob_bytes: 8192,
              packs_added: 1,
              bytes_added: 1024,
              duration_seconds: 0.8,
            },
          ],
        }),
        { status: 200, headers: { "Content-Type": "application/json" } },
      ),
    );
    const close = vi.fn();

    render(BackupDrawer, {
      session: "short-lived",
      onclose: close,
      onauthfailure: vi.fn(),
    });

    expect(await screen.findByText("/var/backups/docbank")).toBeTruthy();
    expect(
      screen.getByText("weekly").compareDocumentPosition(screen.getByText("Backup")) &
        Node.DOCUMENT_POSITION_FOLLOWING,
    ).toBeTruthy();
    expect(screen.getByText("Incremental")).toBeTruthy();
    expect(screen.getByText("Full")).toBeTruthy();
    expect(screen.getByText("Folder")).toBeTruthy();
    expect(screen.getByRole("columnheader", { name: "Size added" })).toBeTruthy();
    expect(screen.getByRole("link", { name: "Open backup settings" }).getAttribute("href")).toBe(
      "/settings#backups",
    );

    await fireEvent.click(screen.getByRole("button", { name: "Close backup snapshots" }));
    expect(close).toHaveBeenCalledOnce();
  });

  it("links to backup settings when no folder is configured", async () => {
    vi.spyOn(globalThis, "fetch").mockResolvedValueOnce(
      new Response(
        JSON.stringify({
          code: "backup_repository",
          detail: "no backup repository configured; pass repo or set [backup] repo in config.toml",
        }),
        { status: 400, headers: { "Content-Type": "application/json" } },
      ),
    );
    render(BackupDrawer, { session: "short-lived", onclose: vi.fn(), onauthfailure: vi.fn() });
    expect(await screen.findByText("No backup folder")).toBeTruthy();
    expect(screen.getByRole("link", { name: "Open backup settings" }).getAttribute("href")).toBe(
      "/settings#backups",
    );
    expect(document.body.textContent).not.toContain("docbank ");
    expect(screen.queryByRole("button", { name: "Refresh backup snapshots" })).toBeNull();
  });

  it("links to backup settings for an empty repository", async () => {
    vi.spyOn(globalThis, "fetch").mockResolvedValueOnce(
      new Response(
        JSON.stringify({ repository: { id: "demo", path: "/demo/backups" }, items: [] }),
        {
          status: 200,
          headers: { "Content-Type": "application/json" },
        },
      ),
    );
    render(BackupDrawer, { session: "short-lived", onclose: vi.fn(), onauthfailure: vi.fn() });
    expect(await screen.findByText("No snapshots yet")).toBeTruthy();
    expect(screen.getByRole("link", { name: "Open backup settings" })).toBeTruthy();
    expect(document.body.textContent).not.toContain("docbank ");
  });
});
