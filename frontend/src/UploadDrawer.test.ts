import * as actions from "./action-events.js";
import { afterEach, describe, expect, it, vi } from "vite-plus/test";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/svelte";
import UploadDrawer from "./UploadDrawer.svelte";
import { APIError } from "./api-transport.js";
import * as upload from "./upload.js";
import * as folders from "./uploadFolders.js";
import { getToasts } from "./toast.svelte.js";

const reports = {
  id: 3,
  name: "Reports",
  path: "/Reports",
  kind: "dir",
  size: 0,
  revision: 1,
  created_at: "",
  modified_at: "",
} as const;

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

describe("upload documents drawer", () => {
  it("offers recovery when reconnecting fails", async () => {
    const reconnect = vi.fn();
    render(UploadDrawer, {
      session: "session",
      channel: { uploadFile: vi.fn() },
      directory: reports,
      disabledReason: "Disconnected",
      connectionState: "failed",
      onreconnect: reconnect,
      onclose: vi.fn(),
      oncomplete: vi.fn(),
      onauthfailure: vi.fn(),
    });

    expect(screen.getByRole("alert").textContent).toContain("Run `docbank web` again");
    await fireEvent.click(screen.getByRole("button", { name: "Reconnect" }));
    expect(reconnect).toHaveBeenCalledOnce();
  });

  it.each(["added", "skipped"] as const)(
    "hashes and uploads selected files before refreshing the directory: %s",
    async (status) => {
      const action = vi.spyOn(actions, "reportAction").mockImplementation(() => {});
      const failure = vi.spyOn(actions, "reportFailure").mockImplementation(() => {});
      const hash = "a".repeat(64);
      vi.spyOn(upload, "hashFile").mockImplementation(async (file, _signal, onprogress) => {
        onprogress({ processed: file.size, total: file.size });
        return hash;
      });
      const channel: upload.UploadTransport = {
        uploadFile: vi.fn(
          async (
            parentID: number,
            file: File,
            expectedHash: string,
            _signal: AbortSignal,
            onprogress: (progress: upload.TransferProgress) => void,
          ) => {
            onprogress({ processed: file.size, total: file.size });
            return {
              status,
              computed_hash: expectedHash,
              computed_size: file.size,
              node: {
                id: 8,
                parent_id: parentID,
                name: file.name,
                kind: "file" as const,
                blob_hash: expectedHash,
                size: file.size,
                revision: 1,
                created_at: "2026-07-28T00:00:00Z",
                modified_at: "2026-07-28T00:00:00Z",
              },
            };
          },
        ),
      };
      const complete = vi.fn();

      render(UploadDrawer, {
        session: "session",
        channel,
        directory: reports,
        onclose: vi.fn(),
        oncomplete: complete,
        onauthfailure: vi.fn(),
      });

      const file = new File(["quarterly"], "quarterly.txt", {
        type: "text/plain",
      });
      await fireEvent.change(screen.getByLabelText("Choose local files"), {
        target: { files: [file] },
      });
      await fireEvent.click(screen.getByRole("button", { name: "Upload 1 file" }));

      if (status === "skipped") {
        await waitFor(() => expect(complete).toHaveBeenCalledOnce());
        expect(action).not.toHaveBeenCalled();
        expect(failure).not.toHaveBeenCalled();
        return;
      }
      expect(await screen.findByText("Added")).toBeTruthy();
      await waitFor(() => expect(complete).toHaveBeenCalledOnce());
      expect(action).toHaveBeenCalledExactlyOnceWith("session", "document_added");
      expect(failure).not.toHaveBeenCalled();
      expect(upload.hashFile).toHaveBeenCalledOnce();
      expect(channel.uploadFile).toHaveBeenCalledWith(
        3,
        file,
        hash,
        expect.any(AbortSignal),
        expect.any(Function),
        false,
      );
    },
  );

  it("refreshes and reports an unconfirmed outcome after cancellation", async () => {
    const failure = vi.spyOn(actions, "reportFailure").mockImplementation(() => {});
    const hash = "a".repeat(64);
    vi.spyOn(upload, "hashFile").mockResolvedValue(hash);
    const channel: upload.UploadTransport = {
      uploadFile: vi.fn(
        async (
          _parentID: number,
          _file: File,
          _expectedHash: string,
          signal: AbortSignal,
          onprogress: (progress: upload.TransferProgress) => void,
        ) =>
          await new Promise<never>((_resolve, reject) => {
            onprogress({ processed: 0, total: 9 });
            signal.addEventListener(
              "abort",
              () => reject(new DOMException("The operation was aborted.", "AbortError")),
              { once: true },
            );
          }),
      ),
    };
    const complete = vi.fn();

    render(UploadDrawer, {
      session: "session",
      channel,
      directory: reports,
      onclose: vi.fn(),
      oncomplete: complete,
      onauthfailure: vi.fn(),
    });

    const file = new File(["quarterly"], "quarterly.txt", {
      type: "text/plain",
    });
    await fireEvent.change(screen.getByLabelText("Choose local files"), {
      target: { files: [file] },
    });
    await fireEvent.click(screen.getByRole("button", { name: "Upload 1 file" }));
    await fireEvent.click(await screen.findByRole("button", { name: "Cancel current upload" }));

    expect(await screen.findByText("Unconfirmed")).toBeTruthy();
    expect(screen.getByText(/Retry this file to check/)).toBeTruthy();
    await waitFor(() => expect(complete).toHaveBeenCalledOnce());
    expect(failure).not.toHaveBeenCalled();
  });

  it("reports two failed uploads once", async () => {
    const failure = vi.spyOn(actions, "reportFailure").mockImplementation(() => {});
    vi.spyOn(upload, "hashFile").mockResolvedValue("a".repeat(64));
    const channel: upload.UploadTransport = {
      uploadFile: vi.fn().mockRejectedValue(new APIError("Upload failed", 422, "validation")),
    };
    render(UploadDrawer, {
      session: "session",
      channel,
      directory: reports,
      onclose: vi.fn(),
      oncomplete: vi.fn(),
      onauthfailure: vi.fn(),
    });
    await fireEvent.change(screen.getByLabelText("Choose local files"), {
      target: { files: [new File(["a"], "a.txt"), new File(["b"], "b.txt")] },
    });
    await fireEvent.click(screen.getByRole("button", { name: "Upload 2 files" }));
    await waitFor(() => expect(channel.uploadFile).toHaveBeenCalledTimes(2));
    expect(failure).toHaveBeenCalledExactlyOnceWith(
      "session",
      "add",
      expect.objectContaining({ status: 422, code: "validation" }),
    );
  });

  it("reports hashing cancellation without claiming an upload began", async () => {
    vi.spyOn(upload, "hashFile").mockImplementation(
      async (_file, signal) =>
        await new Promise<never>((_resolve, reject) => {
          signal.addEventListener(
            "abort",
            () => reject(new DOMException("The operation was aborted.", "AbortError")),
            { once: true },
          );
        }),
    );
    const channel: upload.UploadTransport = {
      uploadFile: vi.fn(),
    };
    const complete = vi.fn();

    render(UploadDrawer, {
      session: "session",
      channel,
      directory: reports,
      onclose: vi.fn(),
      oncomplete: complete,
      onauthfailure: vi.fn(),
    });

    await fireEvent.change(screen.getByLabelText("Choose local files"), {
      target: {
        files: [new File(["quarterly"], "quarterly.txt", { type: "text/plain" })],
      },
    });
    await fireEvent.click(screen.getByRole("button", { name: "Upload 1 file" }));
    await fireEvent.click(await screen.findByRole("button", { name: "Cancel current upload" }));

    expect(await screen.findByText("Cancelled")).toBeTruthy();
    expect(screen.getByText("Cancelled before upload began.")).toBeTruthy();
    expect(channel.uploadFile).not.toHaveBeenCalled();
    expect(complete).not.toHaveBeenCalled();
  });

  it("keeps a disconnected upload visible as unconfirmed and stops the queue", async () => {
    vi.spyOn(upload, "hashFile").mockResolvedValue("a".repeat(64));
    const channel: upload.UploadTransport = {
      uploadFile: vi.fn(
        async (
          _parentID: number,
          _file: File,
          _expectedHash: string,
          _signal: AbortSignal,
          onprogress: (progress: upload.TransferProgress) => void,
        ) => {
          onprogress({ processed: 0, total: 9 });
          throw new upload.UploadChannelError("verified channel ended");
        },
      ),
    };
    const complete = vi.fn();

    render(UploadDrawer, {
      session: "session",
      channel,
      directory: reports,
      onclose: vi.fn(),
      oncomplete: complete,
      onauthfailure: vi.fn(),
    });
    await fireEvent.change(screen.getByLabelText("Choose local files"), {
      target: {
        files: [new File(["quarterly"], "quarterly.txt"), new File(["appendix"], "appendix.txt")],
      },
    });
    await fireEvent.click(screen.getByRole("button", { name: "Upload 2 files" }));

    expect(await screen.findByText("Unconfirmed")).toBeTruthy();
    expect(screen.getByText(/Retry this file to check whether it was added/)).toBeTruthy();
    expect(channel.uploadFile).toHaveBeenCalledOnce();
    await waitFor(() => expect(complete).toHaveBeenCalledOnce());
    vi.mocked(channel.uploadFile).mockRejectedValue(new upload.UploadChannelError("Lookup failed"));
    await fireEvent.click(screen.getByRole("button", { name: "Upload 2 files" }));
    await waitFor(() => expect(channel.uploadFile).toHaveBeenCalledTimes(2));
    expect(await screen.findByText("Unconfirmed")).toBeTruthy();
    await fireEvent.click(screen.getByRole("button", { name: "Upload 2 files" }));
    await waitFor(() => expect(channel.uploadFile).toHaveBeenCalledTimes(3));
    expect(vi.mocked(channel.uploadFile).mock.calls[1][5]).toBe(true);
    expect(vi.mocked(channel.uploadFile).mock.calls[2][5]).toBe(true);
    vi.mocked(channel.uploadFile).mockRejectedValue(
      new APIError(
        "Stored content could not be verified. Run docbank vault verify to identify the problem.",
        409,
        "content_unavailable",
      ),
    );
    await fireEvent.click(await screen.findByRole("button", { name: "Upload 2 files" }));
    expect(await screen.findByText(/Run docbank vault verify/)).toBeTruthy();
    expect(screen.getByText("Unconfirmed")).toBeTruthy();
    expect(vi.mocked(channel.uploadFile).mock.calls[3][5]).toBe(true);
  });
});

it("passes folder uploads to uploadParent and retries in place", async () => {
  vi.spyOn(upload, "hashFile").mockResolvedValue("a".repeat(64));
  const parents: number[] = [];
  let fail = true;
  const channel: upload.UploadTransport = {
    uploadFile: async (parentID, file, hash) => {
      parents.push(parentID);
      if (fail) {
        fail = false;
        throw new Error("Temporary upload failure");
      }
      return {
        status: "added",
        computed_hash: hash,
        computed_size: file.size,
        node: {
          id: 20,
          parent_id: parentID,
          name: file.name,
          kind: "file",
          size: file.size,
          revision: 1,
          created_at: "",
          modified_at: "",
        },
      };
    },
  };
  const uploadParent = vi.spyOn(folders, "uploadParent").mockResolvedValue(12);
  const complete = vi.fn();
  render(UploadDrawer, {
    session: "session",
    channel,
    directory: {
      id: 3,
      path: "/Work",
      name: "Work",
      kind: "dir",
      size: 0,
      revision: 1,
      created_at: "",
      modified_at: "",
    },
    onclose: vi.fn(),
    oncomplete: complete,
    onauthfailure: vi.fn(),
  });
  const first = new File(["a"], "summary.txt");
  const second = new File(["b"], "summary.txt");
  Object.defineProperty(first, "webkitRelativePath", { value: "Reports/Q1/summary.txt" });
  Object.defineProperty(second, "webkitRelativePath", { value: "Reports/Q2/summary.txt" });
  await fireEvent.change(screen.getByLabelText("Choose local folder"), {
    target: { files: [first, second] },
  });
  for (const quarter of ["Q1", "Q2"])
    screen.getByRole("button", { name: `Remove Reports/${quarter}/summary.txt from upload` });
  await fireEvent.click(screen.getByRole("button", { name: "Upload 2 files" }));
  await screen.findByText("Failed");
  await waitFor(() => expect(complete).toHaveBeenCalledOnce());
  await fireEvent.click(await screen.findByRole("button", { name: "Upload 1 file" }));
  await waitFor(() => expect(complete).toHaveBeenCalledTimes(2));
  expect(parents).toEqual([12, 12, 12]);
  expect(
    uploadParent.mock.calls.map(([file, root]) => [file.webkitRelativePath, root.id, root.path]),
  ).toEqual([
    ["Reports/Q1/summary.txt", 3, "/Work"],
    ["Reports/Q2/summary.txt", 3, "/Work"],
    ["Reports/Q1/summary.txt", 3, "/Work"],
  ]);
});

it("asks before closing stops a running upload, then says what was not uploaded", async () => {
  vi.spyOn(actions, "reportFailure").mockImplementation(() => {});
  vi.spyOn(upload, "hashFile").mockResolvedValue("a".repeat(64));
  let signal!: AbortSignal;
  const channel: upload.UploadTransport = {
    uploadFile: vi.fn(
      async (
        _parentID: number,
        _file: File,
        _hash: string,
        active: AbortSignal,
        onprogress: (progress: upload.TransferProgress) => void,
      ) =>
        await new Promise<never>((_resolve, reject) => {
          signal = active;
          onprogress({ processed: 0, total: 1 });
          active.addEventListener("abort", () =>
            reject(new DOMException("Canceled", "AbortError")),
          );
        }),
    ),
  };
  const close = vi.fn();
  const complete = vi.fn(() => expect(close).not.toHaveBeenCalled());

  render(UploadDrawer, {
    session: "session",
    channel,
    directory: reports,
    onclose: close,
    oncomplete: complete,
    onauthfailure: vi.fn(),
  });
  await fireEvent.change(screen.getByLabelText("Choose local files"), {
    target: { files: [new File(["a"], "a.txt"), new File(["b"], "b.txt")] },
  });
  await fireEvent.click(screen.getByRole("button", { name: "Upload 2 files" }));
  await waitFor(() => expect(channel.uploadFile).toHaveBeenCalledOnce());

  const drawer = screen.getByRole("dialog", { name: "Upload documents" });
  const question = "Stop uploading 2 remaining files?";
  for (const leave of [
    () => fireEvent.click(screen.getByRole("button", { name: "Close upload documents" })),
    () => fireEvent.keyDown(document.body, { key: "Escape" }),
    async () => {
      await fireEvent.pointerDown(drawer.parentElement!);
      await fireEvent.pointerUp(drawer.parentElement!);
      await fireEvent.click(drawer.parentElement!);
    },
  ]) {
    await leave();
    const dialog = await screen.findByRole("dialog", { name: question });
    await fireEvent.click(within(dialog).getByRole("button", { name: "Keep uploading" }));
    await waitFor(() => expect(screen.queryByRole("dialog", { name: question })).toBeNull());
  }
  expect(signal.aborted).toBe(false);
  expect(close).not.toHaveBeenCalled();

  await fireEvent.click(screen.getByRole("button", { name: "Close upload documents" }));
  await fireEvent.click(await screen.findByRole("button", { name: "Stop upload" }));
  await waitFor(() => expect(close).toHaveBeenCalledOnce());
  expect(signal.aborted).toBe(true);
  expect(complete).toHaveBeenCalledOnce();
  expect(getToasts().map((toast) => toast.message)).toContain(
    "Upload stopped. 1 file was not uploaded, and 1 could not be confirmed.",
  );
});

it("keeps the question current, and drops it once the upload finishes", async () => {
  vi.spyOn(upload, "hashFile").mockResolvedValue("a".repeat(64));
  let finish!: (receipt: Awaited<ReturnType<upload.UploadTransport["uploadFile"]>>) => void;
  const channel: upload.UploadTransport = {
    uploadFile: vi.fn<upload.UploadTransport["uploadFile"]>(
      () => new Promise((resolve) => (finish = resolve)),
    ),
  };
  const close = vi.fn();

  render(UploadDrawer, {
    session: "session",
    channel,
    directory: reports,
    onclose: close,
    oncomplete: vi.fn(),
    onauthfailure: vi.fn(),
  });
  await fireEvent.change(screen.getByLabelText("Choose local files"), {
    target: { files: [new File(["a"], "a.txt"), new File(["b"], "b.txt")] },
  });
  await fireEvent.click(screen.getByRole("button", { name: "Upload 2 files" }));
  await waitFor(() => expect(channel.uploadFile).toHaveBeenCalledOnce());
  await fireEvent.click(screen.getByRole("button", { name: "Close upload documents" }));
  await screen.findByRole("dialog", { name: "Stop uploading 2 remaining files?" });

  finish({ status: "added" } as Parameters<typeof finish>[0]);
  const question = "Stop uploading 1 remaining file?";
  await screen.findByRole("dialog", { name: question });
  await waitFor(() => expect(channel.uploadFile).toHaveBeenCalledTimes(2));
  finish({ status: "added" } as Parameters<typeof finish>[0]);
  await waitFor(() => expect(screen.queryByRole("dialog", { name: question })).toBeNull());
  expect(close).not.toHaveBeenCalled();
});

it("keeps the queue fixed while a stopped upload refreshes the folder", async () => {
  vi.spyOn(actions, "reportFailure").mockImplementation(() => {});
  vi.spyOn(upload, "hashFile").mockResolvedValue("a".repeat(64));
  const channel: upload.UploadTransport = {
    uploadFile: vi.fn<upload.UploadTransport["uploadFile"]>(
      async (_parentID, _file, _hash, active, onprogress) => {
        onprogress({ processed: 0, total: 1 });
        return await new Promise<never>((_resolve, reject) =>
          active.addEventListener("abort", () =>
            reject(new DOMException("Canceled", "AbortError")),
          ),
        );
      },
    ),
  };
  let refreshed!: () => void;
  const complete = vi.fn(() => new Promise<void>((resolve) => (refreshed = resolve)));
  const close = vi.fn();
  render(UploadDrawer, {
    session: "session",
    channel,
    directory: reports,
    onclose: close,
    oncomplete: complete,
    onauthfailure: vi.fn(),
  });
  await fireEvent.change(screen.getByLabelText("Choose local files"), {
    target: { files: [new File(["a"], "a.txt"), new File(["b"], "b.txt")] },
  });
  await fireEvent.click(screen.getByRole("button", { name: "Upload 2 files" }));
  await waitFor(() => expect(channel.uploadFile).toHaveBeenCalledOnce());
  await fireEvent.click(screen.getByRole("button", { name: "Close upload documents" }));
  await fireEvent.click(await screen.findByRole("button", { name: "Stop upload" }));
  await waitFor(() => expect(complete).toHaveBeenCalledOnce());

  expect(screen.queryByRole("button", { name: /^Upload \d+ files?$/ })).toBeNull();
  expect(screen.queryByRole("button", { name: "Remove b.txt from upload" })).toBeNull();
  for (const name of ["Cancel current upload", "Choose files"])
    expect((screen.getByRole("button", { name }) as HTMLButtonElement).disabled).toBe(true);
  refreshed();
  await waitFor(() => expect(close).toHaveBeenCalledOnce());
  expect(getToasts().map((toast) => toast.message)).toContain(
    "Upload stopped. 1 file was not uploaded, and 1 could not be confirmed.",
  );
});
