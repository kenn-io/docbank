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
  async function startBatch(selection: number | number[], hosted = false) {
    vi.spyOn(upload, "hashFile").mockResolvedValue("a".repeat(64));
    vi.spyOn(actions, "reportAction").mockImplementation(() => {});
    const finish = new Map<string, (status: "added" | "skipped") => void>();
    const uploadFile = vi.fn<upload.UploadTransport["uploadFile"]>(
      async (_, file, hash, signal, progress) =>
        new Promise((resolve, reject) => {
          progress({ processed: 0, total: file.size });
          signal.addEventListener("abort", () => reject(signal.reason));
          finish.set(file.name, (status) =>
            resolve({
              status,
              computed_size: file.size,
              computed_hash: hash,
              node: { ...reports, kind: "file", name: file.name },
            }),
          );
        }),
    );
    const close = vi.fn();
    const openAnother = vi.fn<NonNullable<upload.UploadTransport["openAnother"]>>(async () => ({
      uploadFile,
      close,
    }));
    const complete = vi.fn();
    const onclose = vi.fn();
    render(UploadDrawer, {
      session: "session",
      channel: { uploadFile, openAnother },
      directory: reports,
      hosted: hosted
        ? {
            provider: "test",
            vaultID: "id",
            configRevision: "1",
            name: "Vault",
            service: "work",
            origin: "https://example.org",
            browserOrigin: "https://example.org",
          }
        : undefined,
      onclose,
      oncomplete: complete,
      onauthfailure: vi.fn(),
    });
    const sizes = typeof selection === "number" ? Array<number>(selection).fill(1) : selection;
    const files = sizes.map((size, i) => new File([new Uint8Array(size)], i + ".txt"));
    await fireEvent.change(screen.getByLabelText("Choose local files"), { target: { files } });
    const start = () =>
      fireEvent.click(screen.getByRole("button", { name: "Upload " + files.length + " files" }));
    return { start, finish, uploadFile, openAnother, close, complete, onclose };
  }

  it("uploads four files at once and refreshes once after out-of-order receipts", async () => {
    const { start, finish, uploadFile, close, complete } = await startBatch(6);
    await start();
    await waitFor(() => expect(uploadFile).toHaveBeenCalledTimes(4));
    expect(new Set(uploadFile.mock.contexts).size).toBe(4);
    finish.get("2.txt")!("skipped");
    await waitFor(() => expect(uploadFile).toHaveBeenCalledTimes(5));
    finish.get("4.txt")!("added");
    await waitFor(() => expect(uploadFile).toHaveBeenCalledTimes(6));
    for (const i of [5, 3, 1]) finish.get(i + ".txt")!("added");
    await screen.findAllByText("Added");
    expect(complete).not.toHaveBeenCalled();
    finish.get("0.txt")!("added");
    await waitFor(() => expect(complete).toHaveBeenCalledOnce());
    expect(close).toHaveBeenCalledTimes(3);
    for (const [name] of finish) {
      const row = screen.getByText(name).closest("li")!;
      expect(within(row).getByText(name === "2.txt" ? "Already present" : "Added")).toBeTruthy();
    }
  });

  it("finishes small files first, then sends larger files one at a time on the main connection", async () => {
    const limit = 256 * 1024;
    const { start, finish, uploadFile, openAnother, close, complete } = await startBatch([
      limit + 1,
      limit,
      4 * 1024 * 1024,
      1,
    ]);
    await start();
    await waitFor(() => expect(finish.size).toBe(2));
    expect([...finish.keys()].sort()).toEqual(["1.txt", "3.txt"]);
    expect(openAnother).toHaveBeenCalledOnce();
    finish.get("1.txt")!("added");
    await screen.findByText("Added");
    expect(uploadFile).toHaveBeenCalledTimes(2);
    finish.get("3.txt")!("added");
    await waitFor(() => expect(finish.has("0.txt")).toBe(true));
    expect(close).toHaveBeenCalledOnce();
    expect(uploadFile).toHaveBeenCalledTimes(3);
    finish.get("0.txt")!("added");
    await waitFor(() => expect(finish.has("2.txt")).toBe(true));
    for (const connection of uploadFile.mock.contexts.slice(2)) {
      expect(connection).toHaveProperty("openAnother", openAnother);
    }
    finish.get("2.txt")!("added");
    await waitFor(() => expect(complete).toHaveBeenCalledOnce());
  });

  it.each(["channel failure", "user stop"])("leaves two files unsent: %s", async (reason) => {
    vi.spyOn(actions, "reportFailure").mockImplementation(() => {});
    const { start, uploadFile, finish, complete, onclose } = await startBatch(6);
    let fail: ((cause: Error) => void) | undefined;
    if (reason === "channel failure") {
      uploadFile.mockReturnValueOnce(
        new Promise<never>((_, reject) => {
          fail = reject;
        }),
      );
    }
    await start();
    await waitFor(() => expect(uploadFile).toHaveBeenCalledTimes(4));
    if (fail) {
      fail(new upload.UploadChannelError("Disconnected"));
      await screen.findByText("Failed");
    }
    await fireEvent.click(screen.getByRole("button", { name: "Close upload documents" }));
    if (reason === "channel failure") {
      await screen.findByRole("dialog", { name: "Stop uploading 3 remaining files?" });
      await fireEvent.click(screen.getByRole("button", { name: "Keep uploading" }));
      for (const resolve of finish.values()) resolve("added");
      await waitFor(() => expect(screen.getAllByText("Added")).toHaveLength(3));
    } else {
      await fireEvent.click(await screen.findByRole("button", { name: "Stop upload" }));
      await waitFor(() => expect(onclose).toHaveBeenCalledOnce());
      expect(screen.getAllByText("Unconfirmed")).toHaveLength(4);
      expect(getToasts().map((toast) => toast.message)).toContain(
        "Upload stopped. 2 files were not uploaded, and 4 could not be confirmed.",
      );
    }
    await waitFor(() => expect(complete).toHaveBeenCalledOnce());
    expect(uploadFile).toHaveBeenCalledTimes(4);
  });

  it.each(["unavailable", "stalled", "hosted", "large files"])(
    "finishes on the main channel: %s",
    async (mode) => {
      const selection = mode === "large files" ? [4 * 1024 * 1024, 4 * 1024 * 1024] : 2;
      const { start, finish, openAnother, complete } = await startBatch(
        selection,
        mode === "hosted",
      );
      // On a narrow screen the drawer covers the vault switcher.
      expect(document.body.textContent.includes("Vault on work")).toBe(mode === "hosted");
      if (mode === "stalled") {
        openAnother.mockImplementation(
          (signal) =>
            new Promise((_, reject) => {
              signal.addEventListener("abort", () => reject(signal.reason));
            }),
        );
      } else {
        openAnother.mockRejectedValue(new Error("Connection unavailable"));
      }
      await start();
      for (const name of ["0.txt", "1.txt"]) {
        await waitFor(() => expect(finish.has(name)).toBe(true));
        finish.get(name)!("added");
      }
      await waitFor(() => expect(complete).toHaveBeenCalledOnce());
      expect(openAnother).toHaveBeenCalledTimes(
        mode === "hosted" || mode === "large files" ? 0 : 1,
      );
      if (mode === "stalled") expect(openAnother.mock.calls[0][0].aborted).toBe(true);
    },
  );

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
    await fireEvent.click(await screen.findByRole("button", { name: "Cancel upload" }));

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
    await waitFor(() =>
      expect(failure).toHaveBeenCalledExactlyOnceWith(
        "session",
        "add",
        expect.objectContaining({ status: 422, code: "validation" }),
      ),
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
    await fireEvent.click(await screen.findByRole("button", { name: "Cancel upload" }));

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
    await fireEvent.click(await screen.findByRole("button", { name: "Upload 2 files" }));
    await waitFor(() => expect(channel.uploadFile).toHaveBeenCalledTimes(2));
    expect(await screen.findByText("Unconfirmed")).toBeTruthy();
    await fireEvent.click(await screen.findByRole("button", { name: "Upload 2 files" }));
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
  for (const name of ["Cancel upload", "Choose files"])
    expect((screen.getByRole("button", { name }) as HTMLButtonElement).disabled).toBe(true);
  refreshed();
  await waitFor(() => expect(close).toHaveBeenCalledOnce());
  expect(getToasts().map((toast) => toast.message)).toContain(
    "Upload stopped. 1 file was not uploaded, and 1 could not be confirmed.",
  );
});
