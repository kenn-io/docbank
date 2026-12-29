import { afterEach, describe, expect, it, vi } from "vite-plus/test";
import { DaemonSocket } from "./upload-test-fixtures.js";
import { utf8ToBytes } from "@noble/hashes/utils.js";
import type { UploadReceipt } from "./generated/docbank.js";
import { APIError } from "./api-transport.js";
import {
  hashFile,
  photoImportDeclaration,
  UploadChannelError,
  UploadProofError,
  validateUploadReceipt,
  VerifiedUploadChannel,
} from "./upload.js";

import { photoSelectionFiles } from "./photo-test-fixtures.js";

const testToken = "browser-session";
const testUploadSecret = "AQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQE";

function oversizedPhotoFiles(): File[] {
  const folder = ["旅".repeat(70), "旅".repeat(70), "旅".repeat(70)].join("/");
  return Array.from({ length: 12000 }, (_, index) => {
    const file = new File([], `photo-${index}.JPG`, { lastModified: 0 });
    Object.defineProperty(file, "webkitRelativePath", { value: `${folder}/${file.name}` });
    return file;
  });
}

const channelFor = (socket: unknown, onfail?: () => void) =>
  new VerifiedUploadChannel(
    { token: testToken, uploadSecret: testUploadSecret },
    () => socket as WebSocket,
    onfail,
  );

async function connected(socket: unknown, onfail?: () => void) {
  const channel = channelFor(socket, onfail);
  await channel.connect();
  return channel;
}

// Resolves when the daemon receives the upload's opening frame.
const beginOf = (socket: DaemonSocket) =>
  new Promise<void>((resolve) => {
    socket.onbegin = () => resolve();
  });

afterEach(() => {
  vi.useRealTimers();
});

describe("verified browser upload", () => {
  it("requires a fresh daemon proof on each extra connection", async () => {
    const sockets: DaemonSocket[] = [];
    const main = new VerifiedUploadChannel(
      { token: testToken, uploadSecret: testUploadSecret },
      () => {
        const socket = new DaemonSocket();
        socket.proofValid = sockets.length < 2;
        sockets.push(socket);
        return socket as unknown as WebSocket;
      },
    );
    await main.connect();
    const opening = new AbortController();
    const extra = await main.openAnother(opening.signal);
    opening.abort();
    expect(sockets[1].closed).toBe(false);
    extra.close();
    expect(sockets[1].closed).toBe(true);
    await expect(main.openAnother(new AbortController().signal)).rejects.toBeInstanceOf(
      UploadProofError,
    );
    expect(sockets[2].frames).toEqual([expect.stringContaining("authenticate")]);
    expect(sockets[2].closed).toBe(true);
    expect(sockets[0].closed).toBe(false);
    main.close();
  });

  it("closes an extra connection when opening is cancelled", async () => {
    const socket = new DaemonSocket();
    const opening = new AbortController();
    const pending = channelFor(socket).openAnother(opening.signal);
    opening.abort();
    await expect(pending).rejects.toMatchObject({ name: "AbortError" });
    expect(socket.closed).toBe(true);
    expect(socket.frames).toHaveLength(0);
  });

  it("waits for a slow stored-content check while bytes advance", async () => {
    const socket = new DaemonSocket();
    socket.ready = false;
    const channel = await connected(socket);
    vi.useFakeTimers();
    const hash = "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad";
    const upload = channel.uploadFile(
      2,
      new File(["abc"], "report.txt"),
      hash,
      new AbortController().signal,
      () => {},
      true,
    );
    for (const verified_size of [1, 2]) {
      await vi.advanceTimersByTimeAsync(40_000);
      socket.emit({ type: "verification_progress", request_id: socket.requestID, verified_size });
      await vi.advanceTimersByTimeAsync(0);
    }
    await vi.advanceTimersByTimeAsync(40_000);
    socket.emit({
      type: "receipt",
      request_id: socket.requestID,
      receipt: {
        status: "skipped",
        computed_hash: hash,
        computed_size: 3,
        node: { parent_id: 2, name: "report.txt", blob_hash: hash, size: 3 },
      },
    });
    expect((await upload).status).toBe("skipped");
    expect(socket.frames.some((frame) => typeof frame !== "string")).toBe(false);
  });

  it("renews the ready deadline while a backup blocks the upload", async () => {
    const socket = new DaemonSocket();
    socket.ready = false;
    const began = beginOf(socket);
    const channel = await connected(socket);
    vi.useFakeTimers();
    const hash = "a".repeat(64);
    const file = new File(["abc"], "report.txt");
    const upload = channel.uploadFile(2, file, hash, new AbortController().signal, () => {});
    await began;
    const result = upload.catch((cause) => cause);
    for (let i = 0; i < 3; i++) {
      await vi.advanceTimersByTimeAsync(30_000);
      socket.emit({ type: "waiting", request_id: socket.requestID });
      await vi.advanceTimersByTimeAsync(0);
    }
    expect(socket.frames.some((frame) => typeof frame !== "string")).toBe(false);
    socket.onend = () =>
      socket.emit({
        type: "receipt",
        request_id: socket.requestID,
        receipt: {
          status: "added",
          computed_hash: hash,
          computed_size: file.size,
          node: { parent_id: 2, name: file.name, blob_hash: hash, size: file.size },
        },
      });
    socket.emit({ type: "ready", request_id: socket.requestID });
    expect(await result).toMatchObject({ status: "added" });
  });

  it.each(["begin", "verification_progress", "waiting"])(
    "ends a silent upload after %s",
    async (stage) => {
      const socket = new DaemonSocket();
      socket.ready = false;
      const began = beginOf(socket);
      const channel = await connected(socket);
      vi.useFakeTimers();
      const upload = channel.uploadFile(
        2,
        new File(["abc"], "report.txt"),
        "a".repeat(64),
        new AbortController().signal,
        () => {},
        stage === "verification_progress",
      );
      await began;
      const failure = expect(upload).rejects.toBeInstanceOf(UploadChannelError);
      if (stage !== "begin")
        socket.emit({ type: stage, request_id: socket.requestID, verified_size: 1 });
      await vi.advanceTimersByTimeAsync(60_000);
      await failure;
      expect(socket.closed).toBe(true);
      expect(socket.frames.some((frame) => typeof frame !== "string")).toBe(false);
    },
  );

  it("waits for daemon progress when a proxy buffers a slow upload", async () => {
    const socket = new DaemonSocket();
    const channel = await connected(socket);
    const file = new File([new Uint8Array(4 * 1024 * 1024)], "report.bin");
    const hash = "a".repeat(64);
    const bytesPerSecond = 100_000 / 4;
    vi.useFakeTimers();
    // The proxy drains bufferedAmount immediately but delivers only a quarter of 100 KB/s.
    let deliveredAt = Date.now();
    let sent = 0;
    socket.onbinary = () => {
      const frame = socket.frames.at(-1) as ArrayBuffer;
      if (frame.byteLength > 30 * bytesPerSecond) return socket.close();
      sent += frame.byteLength;
      const received = sent;
      deliveredAt = Math.max(deliveredAt, Date.now()) + (1000 * frame.byteLength) / bytesPerSecond;
      if (received < file.size) {
        setTimeout(
          () =>
            socket.emit({
              type: "upload_progress",
              request_id: socket.requestID,
              verified_size: received,
            }),
          deliveredAt - Date.now(),
        );
      }
    };
    socket.onend = () => {
      setTimeout(
        () =>
          socket.emit({
            type: "receipt",
            request_id: socket.requestID,
            receipt: {
              status: "added",
              computed_hash: hash,
              computed_size: file.size,
              node: { parent_id: 2, name: file.name, blob_hash: hash, size: file.size },
            },
          }),
        deliveredAt - Date.now(),
      );
    };
    const upload = channel.uploadFile(2, file, hash, new AbortController().signal, () => {});
    await vi.advanceTimersByTimeAsync(1000);
    expect(sent).toBeLessThanOrEqual(512 * 1024);
    await Promise.all([
      expect(upload).resolves.toMatchObject({ status: "added" }),
      vi.advanceTimersByTimeAsync(180_000),
    ]);
  });

  it("rejects repeated verification progress", async () => {
    const socket = new DaemonSocket();
    socket.ready = false;
    const began = beginOf(socket);
    const channel = await connected(socket);
    const upload = channel.uploadFile(
      2,
      new File(["abc"], "report.txt"),
      "a".repeat(64),
      new AbortController().signal,
      () => {},
      true,
    );
    await began;
    expect(socket.requestID).not.toBe("");
    const failure = expect(upload).rejects.toBeInstanceOf(UploadChannelError);
    socket.emit({ type: "verification_progress", request_id: socket.requestID, verified_size: 1 });
    await Promise.resolve();
    await Promise.resolve();
    socket.emit({ type: "verification_progress", request_id: socket.requestID, verified_size: 1 });
    await failure;
    expect(socket.closed).toBe(true);
  });

  it("sends the detected media type when the browser omits or misreports file.type", async () => {
    const cases: { file: File; want: string }[] = [
      { file: new File(["# Notes\nzebra\n"], "notes.md"), want: "text/markdown" },
      { file: new File(["key: value\n"], "config.yaml"), want: "application/yaml" },
      { file: new File(["plain text\n"], "README"), want: "text/plain" },
      {
        file: new File(["a,b\n1,2\n"], "report.csv", { type: "application/vnd.ms-excel" }),
        want: "text/csv",
      },
      {
        file: new File(
          [new Uint8Array([0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a])],
          "fake.txt",
          {
            type: "text/plain",
          },
        ),
        want: "image/png",
      },
    ];
    for (const entry of cases) {
      const hash = await hashFile(entry.file, new AbortController().signal, () => {});
      const socket = new DaemonSocket();
      socket.ready = false;
      socket.onbegin = () =>
        socket.emit({
          type: "receipt",
          request_id: socket.requestID,
          receipt: {
            status: "skipped",
            computed_hash: hash,
            computed_size: entry.file.size,
            node: {
              parent_id: 2,
              name: entry.file.name,
              blob_hash: hash,
              size: entry.file.size,
            },
          },
        });
      const channel = await connected(socket);
      await channel.uploadFile(2, entry.file, hash, new AbortController().signal, () => {}, true);
      const begin = JSON.parse(socket.frames[1] as string) as { mime_type?: string };
      expect(begin.mime_type, entry.file.name).toBe(entry.want);
    }
  });

  it("accepts a stored receipt before sending retry bytes", async () => {
    const socket = new DaemonSocket();
    socket.ready = false;
    const hash = "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad";
    socket.onbegin = () =>
      socket.emit({
        type: "receipt",
        request_id: socket.requestID,
        receipt: {
          status: "skipped",
          computed_hash: hash,
          computed_size: 3,
          node: { parent_id: 2, name: "renamed.txt", blob_hash: hash, size: 3 },
        },
      });
    const channel = await connected(socket);
    const receipt = await channel.uploadFile(
      2,
      new File(["abc"], "report.txt"),
      hash,
      new AbortController().signal,
      () => {},
      true,
    );
    expect(receipt.status).toBe("skipped");
    expect(socket.frames.some((frame) => typeof frame !== "string")).toBe(false);
    expect(JSON.parse(socket.frames[1] as string).check_existing).toBe(true);
  });

  it("streams package bytes through the daemon-owned socket", async () => {
    const socket = new DaemonSocket();
    const channel = await connected(socket);

    await channel.uploadPackageContainer(
      "package-1",
      new File(["zip"], "production.zip"),
      "4a70fe9aa6436e9b764a7da70d4040be1580bf6796f6e02196f3a1ca1e732c59",
      new AbortController().signal,
      () => {},
    );

    expect(socket.packageContainerID).toBe("package-1");
  });

  it("hashes file bytes incrementally and reports terminal progress", async () => {
    const file = new File(["abc"], "report.txt", { type: "text/plain" });
    const progress: number[] = [];

    const digest = await hashFile(file, new AbortController().signal, (current) =>
      progress.push(current.processed),
    );

    expect(digest).toBe("ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad");
    expect(progress).toEqual([0, 3]);
  });

  it("rejects a server receipt that does not bind the declared authority", () => {
    const hash = "a".repeat(64);
    const receipt: UploadReceipt = {
      status: "added",
      computed_hash: hash,
      computed_size: 3,
      node: {
        id: 9,
        parent_id: 2,
        name: "report.txt",
        kind: "file",
        blob_hash: "b".repeat(64),
        size: 3,
        revision: 1,
        created_at: "2026-07-28T00:00:00Z",
        modified_at: "2026-07-28T00:00:00Z",
      },
    };

    expect(() => validateUploadReceipt(receipt, 2, "report.txt", hash, 3)).toThrow(
      /did not match the declared file authority/,
    );
  });

  it("accepts collision suffixes for additions and provenance matches for skips", () => {
    const hash = "a".repeat(64);
    const receipt: UploadReceipt = {
      status: "added",
      computed_hash: hash,
      computed_size: 3,
      node: {
        id: 9,
        parent_id: 2,
        name: "report (2).txt",
        kind: "file",
        blob_hash: hash,
        size: 3,
        revision: 1,
        created_at: "2026-07-28T00:00:00Z",
        modified_at: "2026-07-28T00:00:00Z",
      },
    };

    expect(() => validateUploadReceipt(receipt, 2, "report.txt", hash, 3)).not.toThrow();
    receipt.status = "skipped";
    receipt.node.name = "renamed-quarterly-report.txt";
    expect(() => validateUploadReceipt(receipt, 2, "report.txt", hash, 3)).not.toThrow();
    receipt.status = "added";
    expect(() => validateUploadReceipt(receipt, 2, "report.txt", hash, 3)).toThrow(
      /did not match the declared file authority/,
    );
  });

  it("sends no file bytes when an endpoint cannot prove daemon ownership", async () => {
    class ImpostorSocket extends EventTarget {
      readonly sent: unknown[] = [];
      readyState: number = WebSocket.OPEN;
      binaryType = "blob";

      constructor() {
        super();
        queueMicrotask(() => this.dispatchEvent(new Event("open")));
      }

      send(data: unknown): void {
        this.sent.push(data);
        queueMicrotask(() =>
          this.dispatchEvent(
            new MessageEvent("message", {
              data: JSON.stringify({ type: "authenticated", proof: "forged" }),
            }),
          ),
        );
      }

      close(): void {
        this.readyState = WebSocket.CLOSED;
        this.dispatchEvent(new Event("close"));
      }
    }

    const socket = new ImpostorSocket();
    const channel = new VerifiedUploadChannel(
      {
        token: "browser-session",
        uploadSecret: "AQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQE",
      },
      () => socket as unknown as WebSocket,
    );

    await expect(channel.connect()).rejects.toThrow(/No file bytes were sent/);
    expect(socket.sent).toHaveLength(1);
    expect(typeof socket.sent[0]).toBe("string");
    expect(String(socket.sent[0])).not.toContain("private document");
  });

  it("retires the channel when cancellation races the terminal receipt", async () => {
    let endUpload: (() => void) | undefined;
    const ended = new Promise<void>((resolve) => {
      endUpload = resolve;
    });
    const socket = new DaemonSocket();
    socket.onend = () => endUpload?.();
    let failed = 0;
    const channel = await connected(socket, () => failed++);
    const controller = new AbortController();
    const upload = channel.uploadFile(
      2,
      new File(["abc"], "report.txt", { type: "text/plain" }),
      "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad",
      controller.signal,
      () => {},
    );
    await ended;
    controller.abort();

    await expect(upload).rejects.toMatchObject({ name: "AbortError" });
    expect(socket.closed).toBe(true);
    expect(failed).toBe(1);
  });

  it("times out a daemon that never proves the upload channel", async () => {
    vi.useFakeTimers();
    const socket = new DaemonSocket();
    socket.authenticate = false;
    const channel = channelFor(socket);

    const connecting = channel.connect();
    const rejected = expect(connecting).rejects.toThrow(/channel ended/);
    await vi.advanceTimersByTimeAsync(10_000);

    await rejected;
    expect(socket.closed).toBe(true);
  });

  it("aborts while waiting for readiness and backpressure", async () => {
    const readySocket = new DaemonSocket();
    readySocket.ready = false;
    const readyChannel = await connected(readySocket);
    const began = beginOf(readySocket);
    const readyController = new AbortController();
    const waitingReady = readyChannel.uploadFile(
      2,
      new File(["abc"], "report.txt"),
      "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad",
      readyController.signal,
      () => {},
    );
    await began;
    readyController.abort();
    await expect(waitingReady).rejects.toMatchObject({ name: "AbortError" });
    expect(readySocket.closed).toBe(true);

    const pressureSocket = new DaemonSocket();
    pressureSocket.bufferedAmount = 3 * 1024 * 1024;
    const pressureChannel = await connected(pressureSocket);
    const pressureController = new AbortController();
    let becameReady: (() => void) | undefined;
    const readyProgress = new Promise<void>((resolve) => {
      becameReady = resolve;
    });
    const waitingPressure = pressureChannel.uploadFile(
      2,
      new File(["abc"], "report.txt"),
      "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad",
      pressureController.signal,
      (progress) => {
        if (progress.processed === 0) becameReady?.();
      },
    );
    await readyProgress;
    pressureController.abort();
    await expect(waitingPressure).rejects.toMatchObject({ name: "AbortError" });
    expect(pressureSocket.closed).toBe(true);
  });

  it("bounds cancellation acknowledgment and rejects a waiter on close", async () => {
    vi.useFakeTimers();
    const cancelSocket = new DaemonSocket();
    cancelSocket.cancelAcknowledgment = false;
    const cancelChannel = await connected(cancelSocket);
    const cancelController = new AbortController();
    let sawCancel: (() => void) | undefined;
    const canceled = new Promise<void>((resolve) => {
      sawCancel = resolve;
    });
    cancelSocket.oncancel = () => sawCancel?.();
    const waitingCancel = cancelChannel.uploadFile(
      2,
      new File(["abc"], "report.txt"),
      "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad",
      cancelController.signal,
      (progress) => {
        if (progress.processed === 0) cancelController.abort();
      },
    );
    const cancelRejected = expect(waitingCancel).rejects.toMatchObject({
      name: "AbortError",
    });
    await canceled;
    await vi.advanceTimersByTimeAsync(10_000);
    await cancelRejected;
    expect(cancelSocket.closed).toBe(true);

    vi.useRealTimers();
    const closeSocket = new DaemonSocket();
    closeSocket.ready = false;
    const closeChannel = await connected(closeSocket);
    const closeBegan = beginOf(closeSocket);
    const waitingClose = closeChannel.uploadFile(
      2,
      new File(["abc"], "report.txt"),
      "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad",
      new AbortController().signal,
      () => {},
    );
    await closeBegan;
    closeChannel.close();
    await expect(waitingClose).rejects.toThrow(/channel ended/);
  });
});

it("plans on the server and streams each photo member between ready and end", async () => {
  const socket = new DaemonSocket();
  const channel = await connected(socket);
  const files = photoSelectionFiles();
  for (const file of files)
    Object.defineProperty(file, "webkitRelativePath", { value: `Trip/${file.name}` });
  const hashes = new Map([
    [files[0], "d7439bee24773bcbfa2d0a97947ee36227b10d1022b1a55847e928965bb6bfde"],
    [files[1], "41e5787e9f28562d07b891b1816b492309d646c0f2829743fa4963a9f9cc1d61"],
    [files[2], "0cab1c9617404faf2b24e221e189ca5945813e14d3f766345b09ca13bbe28ffc"],
  ]);
  const reads = files.map((file) => vi.spyOn(file, "slice"));
  expect(
    await channel.planPhotoImport(
      files,
      "/photos",
      "20000000-0000-4000-8000-000000000001",
      new AbortController().signal,
      vi.fn(),
    ),
  ).toEqual({
    import_id: "import-1",
    groups: [[0, 1], [2]],
    present: [],
    unsupported: [3],
    skip_reasons: { 3: "Unsupported type" },
    hashes: new Map(),
  });
  expect(reads.map((read) => read.mock.calls.length)).toEqual([0, 0, 0, 0]);
  const progress = vi.fn();
  const groupHashes = ["", ""];
  expect(
    await channel.uploadPhotoGroup(
      "import-1",
      0,
      files.slice(0, 2),
      new AbortController().signal,
      progress,
      groupHashes,
    ),
  ).toEqual({ status: "added", asset_id: "photo-1" });
  expect(reads.map((read) => read.mock.calls.length)).toEqual([2, 2, 0, 0]);
  expect(groupHashes).toEqual(files.slice(0, 2).map((file) => hashes.get(file)));
  const frames = socket.frames.map((frame) =>
    typeof frame === "string" ? JSON.parse(frame) : "bytes",
  );
  expect(frames.map((frame) => (frame === "bytes" ? frame : frame.type))).toEqual([
    "authenticate",
    "plan_photo_import",
    "begin_photo_group",
    "bytes",
    "end",
    "bytes",
    "end",
  ]);
  expect(frames[1].files[0]).toEqual({
    relative_path: "Trip/capture.ARW",
    expected_hash: "",
    size: 3,
    modified_time: 1700000000000,
  });
  expect(frames[2].import_id).toBe("import-1");
  expect(frames[1].destination).toBe("/photos");
  expect(frames[1].source_id).toBe("20000000-0000-4000-8000-000000000001");
  expect(frames[2].group).toBe(0);
  expect(frames[2].hashes).toEqual([
    "d7439bee24773bcbfa2d0a97947ee36227b10d1022b1a55847e928965bb6bfde",
    "41e5787e9f28562d07b891b1816b492309d646c0f2829743fa4963a9f9cc1d61",
  ]);
  expect(progress.mock.calls[0]![0]).toBe("hashing");
  expect(progress).toHaveBeenCalledWith("hashing", { processed: 7, total: 7 });
  expect(progress).toHaveBeenLastCalledWith("uploading", {
    processed: 7,
    total: 7,
    submitted: true,
  });
  channel.close();
});

it("rejects a photo plan that doesn't account for every selected file", async () => {
  const socket = new DaemonSocket();
  const channel = await connected(socket);
  const file = new File(["raw"], "capture.ARW");
  await expect(
    channel.planPhotoImport(
      [file],
      "/",
      "20000000-0000-4000-8000-000000000001",
      new AbortController().signal,
      vi.fn(),
    ),
  ).rejects.toThrow(/invalid response/);
  expect(socket.closed).toBe(true);
});

it("accepts a Takeout .json file listed in two groups", async () => {
  const { socket, channel } = await photoChannel();
  const groups = [
    [0, 2],
    [1, 2],
  ];
  socket.plan = { groups, unsupported: [] };
  const files = ["a.jpg", "a-edited.jpg", "a.jpg.json"].map((name) => new File(["x"], name));
  await expect(
    channel.planPhotoImport(
      files,
      "/photos",
      "20000000-0000-4000-8000-000000000001",
      new AbortController().signal,
      vi.fn(),
    ),
  ).resolves.toMatchObject({ groups });
  channel.close();
});

it("hashes only the files the daemon asks for before it plans", async () => {
  const { socket, channel } = await photoChannel();
  socket.needHashes = [1];
  const files = photoSelectionFiles();
  const reads = files.map((file) => vi.spyOn(file, "slice"));
  const progress = vi.fn();
  const plan = await channel.planPhotoImport(
    files,
    "/photos",
    "20000000-0000-4000-8000-000000000001",
    new AbortController().signal,
    progress,
  );
  expect(reads.map((read) => read.mock.calls.length)).toEqual([0, 1, 0, 0]);
  expect(plan.hashes).toEqual(
    new Map([[files[1], "41e5787e9f28562d07b891b1816b492309d646c0f2829743fa4963a9f9cc1d61"]]),
  );
  expect(progress).toHaveBeenLastCalledWith({ processed: 4, total: 4 });
  const declarations = socket.frames
    .filter((frame): frame is string => typeof frame === "string")
    .map((frame) => JSON.parse(frame))
    .filter((frame) => frame.type === "plan_photo_import");
  expect(declarations.map((frame) => frame.files.map((file: any) => file.expected_hash))).toEqual([
    ["", "", "", ""],
    ["", plan.hashes!.get(files[1]), "", ""],
  ]);
  expect(declarations[1].request_id).toBe(declarations[0].request_id);
  channel.close();
});

it("returns the source selected by the daemon's recovery plan", async () => {
  const { socket, channel } = await photoChannel();
  socket.planSourceID = "20000000-0000-4000-8000-000000000011";
  const plan = await channel.planPhotoImport(
    photoSelectionFiles(),
    "/photos",
    "20000000-0000-4000-8000-000000000012",
    new AbortController().signal,
    vi.fn(),
    undefined,
    true,
    true,
  );
  expect(plan.source_id).toBe("20000000-0000-4000-8000-000000000011");
  const declaration = socket.frames
    .filter((frame): frame is string => typeof frame === "string")
    .map((frame) => JSON.parse(frame))
    .find((frame) => frame.type === "plan_photo_import");
  expect(declaration.recovering).toBe(true);
  expect(declaration.checkpointed).toBe(true);
  channel.close();
});

it("reuses a selected file hash when planning on a new channel", async () => {
  const { socket, channel } = await photoChannel();
  const files = photoSelectionFiles();
  const read = vi.spyOn(files[1], "slice");
  const hash = "a".repeat(64);
  socket.needHashes = [1];
  await channel.planPhotoImport(
    files,
    "/photos",
    "20000000-0000-4000-8000-000000000001",
    new AbortController().signal,
    vi.fn(),
    new Map([[files[1], hash]]),
  );
  const declarations = socket.frames
    .filter((frame): frame is string => typeof frame === "string")
    .map((frame) => JSON.parse(frame))
    .filter((frame) => frame.type === "plan_photo_import");
  expect(declarations).toHaveLength(1);
  expect(declarations[0].files[1].expected_hash).toBe(hash);
  expect(read).not.toHaveBeenCalled();
  channel.close();
});

it("answers a second hash request when another import adds a matching size", async () => {
  const { socket, channel } = await photoChannel();
  socket.needHashes = [1];
  socket.followUps = [[1, 2]];
  const files = photoSelectionFiles();
  const reads = files.map((file) => vi.spyOn(file, "slice"));
  const plan = await channel.planPhotoImport(
    files,
    "/photos",
    "20000000-0000-4000-8000-000000000001",
    new AbortController().signal,
    vi.fn(),
  );
  expect(reads.map((read) => read.mock.calls.length)).toEqual([0, 1, 1, 0]);
  expect([...plan.hashes!.keys()]).toEqual([files[1], files[2]]);
  expect(plan.import_id).toBe("import-1");
  socket.needHashes = [];
  await channel.planPhotoImport(
    files,
    "/photos",
    "20000000-0000-4000-8000-000000000002",
    new AbortController().signal,
    vi.fn(),
  );
  expect(socket.closed).toBe(false);
  channel.close();
});

it.each([
  { name: "an index outside the selection", indexes: [4] },
  { name: "a repeated index", indexes: [1, 1] },
])("rejects a hash request with $name", async ({ indexes }) => {
  const { socket, channel } = await photoChannel();
  socket.needHashes = indexes;
  const files = photoSelectionFiles();
  await expect(
    channel.planPhotoImport(
      files,
      "/photos",
      "20000000-0000-4000-8000-000000000001",
      new AbortController().signal,
      vi.fn(),
    ),
  ).rejects.toThrow(/invalid response/);
  expect(socket.closed).toBe(true);
});

it.each([[[2]], [[0, 0]], [[-1]]])("rejects invalid present group indexes %j", async (present) => {
  const { socket, channel } = await photoChannel();
  socket.present = present;
  await expect(
    channel.planPhotoImport(
      photoSelectionFiles(),
      "/photos",
      "20000000-0000-4000-8000-000000000001",
      new AbortController().signal,
      vi.fn(),
    ),
  ).rejects.toThrow(/invalid response/);
});

it("rejects a second hash request that names only hashed files", async () => {
  const { socket, channel } = await photoChannel();
  socket.needHashes = [1];
  socket.followUps = [[1]];
  await expect(
    channel.planPhotoImport(
      photoSelectionFiles(),
      "/photos",
      "20000000-0000-4000-8000-000000000001",
      new AbortController().signal,
      vi.fn(),
    ),
  ).rejects.toThrow(/invalid response/);
  expect(socket.closed).toBe(true);
});

it("keeps the channel usable when hashing for the plan is cancelled", async () => {
  const { socket, channel } = await photoChannel();
  socket.needHashes = [0];
  const files = photoSelectionFiles();
  const controller = new AbortController();
  await expect(
    channel.planPhotoImport(
      files,
      "/photos",
      "20000000-0000-4000-8000-000000000001",
      controller.signal,
      () => controller.abort(),
    ),
  ).rejects.toMatchObject({ name: "AbortError" });
  expect(socket.closed).toBe(false);
  socket.needHashes = [];
  await channel.planPhotoImport(
    files,
    "/photos",
    "20000000-0000-4000-8000-000000000002",
    new AbortController().signal,
    vi.fn(),
  );
  channel.close();
});

it("rejects an oversized folder plan before sending and keeps the channel usable", async () => {
  const socket = new DaemonSocket();
  const channel = await connected(socket);
  const files = oversizedPhotoFiles();
  await expect(
    channel.planPhotoImport(
      files,
      "/",
      "20000000-0000-4000-8000-000000000001",
      new AbortController().signal,
      vi.fn(),
    ),
  ).rejects.toThrow(/Choose fewer files/);
  expect(socket.frames).toHaveLength(1);
  expect(socket.closed).toBe(false);
  await channel.planPhotoImport(
    photoSelectionFiles(),
    "/",
    "20000000-0000-4000-8000-000000000002",
    new AbortController().signal,
    vi.fn(),
  );
  expect(socket.frames).toHaveLength(2);
  channel.close();
});

it("reports terminal submission when an empty photo loses its receipt", async () => {
  const socket = new DaemonSocket();
  const channel = await connected(socket);
  socket.onend = () => queueMicrotask(() => socket.close());
  const progress = vi.fn();
  const empty = new File([], "empty.JPG");
  await expect(
    channel.uploadPhotoGroup("import-1", 0, [empty], new AbortController().signal, progress, [
      await hashFile(empty, new AbortController().signal, () => {}),
    ]),
  ).rejects.toThrow(/channel ended/);
  expect(progress).toHaveBeenLastCalledWith("uploading", {
    processed: 0,
    total: 0,
    submitted: true,
  });
  expect(socket.frames.filter((frame) => typeof frame !== "string")).toHaveLength(0);
});

async function photoChannel(): Promise<{ socket: DaemonSocket; channel: VerifiedUploadChannel }> {
  const socket = new DaemonSocket();
  const channel = await connected(socket);
  return { socket, channel };
}

it("reports a server error that arrives while photo bytes are still sending", async () => {
  const { socket, channel } = await photoChannel();
  socket.onbinary = () => {
    socket.onbinary = undefined;
    socket.emit({
      type: "error",
      request_id: socket.requestID,
      status: 507,
      code: "storage_full",
      detail: "Vault storage is full",
    });
    queueMicrotask(() => socket.close());
  };
  const large = new File([new Uint8Array(3 * 1024 * 1024)], "large.JPG");
  const digest = await hashFile(large, new AbortController().signal, () => {});
  const upload = channel.uploadPhotoGroup(
    "import-1",
    0,
    [large],
    new AbortController().signal,
    vi.fn(),
    [digest],
  );
  await expect(upload).rejects.toBeInstanceOf(APIError);
  await expect(upload).rejects.toMatchObject({
    message: "Vault storage is full",
    status: 507,
    code: "storage_full",
  });
  expect(socket.frames.filter((frame) => typeof frame !== "string")).toHaveLength(1);
  expect(socket.closed).toBe(true);
});

it("retires the channel when a photo file can't be read during upload", async () => {
  const { socket, channel } = await photoChannel();
  const unreadable = new File(["jpg"], "capture.JPG");
  let reads = 0;
  Object.defineProperty(unreadable, "slice", {
    value: (...args: Parameters<Blob["slice"]>) =>
      reads++ === 0
        ? Blob.prototype.slice.apply(unreadable, args)
        : {
            arrayBuffer: () =>
              Promise.reject(new DOMException("File changed on disk", "NotReadableError")),
          },
  });
  const digest = await hashFile(unreadable, new AbortController().signal, () => {});
  const upload = channel.uploadPhotoGroup(
    "import-1",
    0,
    [unreadable],
    new AbortController().signal,
    vi.fn(),
    [digest],
  );
  await expect(upload).rejects.toBeInstanceOf(UploadChannelError);
  await expect(upload).rejects.toThrow("File changed on disk");
  expect(socket.closed).toBe(true);
  const next = new File(["jpg"], "next.JPG");
  const progress = vi.fn();
  await expect(
    channel.uploadPhotoGroup("import-1", 1, [next], new AbortController().signal, progress, [
      await hashFile(next, new AbortController().signal, () => {}),
    ]),
  ).rejects.toThrow(/channel ended/);
  expect(progress).not.toHaveBeenCalled();
});

it("refuses a second photo group while one is active", async () => {
  const { channel } = await photoChannel();
  const firstFile = new File(["jpg"], "first.JPG");
  const secondFile = new File(["jpg"], "second.JPG");
  const first = channel.uploadPhotoGroup(
    "import-1",
    0,
    [firstFile],
    new AbortController().signal,
    vi.fn(),
    [await hashFile(firstFile, new AbortController().signal, () => {})],
  );
  await expect(
    channel.uploadPhotoGroup("import-1", 1, [secondFile], new AbortController().signal, vi.fn(), [
      await hashFile(secondFile, new AbortController().signal, () => {}),
    ]),
  ).rejects.toBeInstanceOf(UploadChannelError);
  await expect(first).resolves.toEqual({ status: "added", asset_id: "photo-1" });
  channel.close();
});

it("counts UTF-8 declaration bytes for folder files at the 8 MiB boundary", () => {
  const limit = 8 * 1024 * 1024;
  const folder = ["旅".repeat(70), "旅".repeat(70), "旅".repeat(70)].join("/");
  const files = Array.from({ length: 10500 }, (_, index) => {
    const file = new File([], `image-${String(index).padStart(5, "0")}.JPG`, { lastModified: 0 });
    Object.defineProperty(file, "webkitRelativePath", {
      value: `${folder}/${file.name}`,
      configurable: true,
    });
    return file;
  });
  const initialSize = utf8ToBytes(JSON.stringify(photoImportDeclaration(files, "/"))).byteLength;
  const remaining = limit - initialSize;
  expect(remaining).toBeGreaterThanOrEqual(0);
  const paddingPerFile = Math.floor(remaining / files.length);
  const paddedFiles = remaining % files.length;
  for (const [index, file] of files.entries()) {
    const padding = "x".repeat(paddingPerFile + (index < paddedFiles ? 1 : 0));
    Object.defineProperty(file, "webkitRelativePath", {
      value: `${folder}/${file.name.replace(".JPG", `${padding}.JPG`)}`,
    });
  }
  expect(utf8ToBytes(JSON.stringify(photoImportDeclaration(files, "/"))).byteLength).toBe(limit);
  const actual = photoImportDeclaration(
    files,
    "/",
    undefined,
    undefined,
    new Map(files.map((file) => [file, "f".repeat(64)])),
  );
  expect(utf8ToBytes(JSON.stringify(actual)).byteLength).toBe(limit);
  const last = files.at(-1)!;
  Object.defineProperty(last, "webkitRelativePath", {
    value: last.webkitRelativePath.replace(".JPG", "x.JPG"),
  });
  expect(() => photoImportDeclaration(files, "/")).toThrow(/Choose fewer files/);

  const mixedFiles = Array.from({ length: 32768 }, (_, index) => {
    const file = new File([], index === 0 ? "image.JPG" : `file-${index}.txt`, {
      lastModified: 0,
    });
    Object.defineProperty(file, "webkitRelativePath", {
      value: `${"x".repeat(130)}/${file.name}`,
    });
    return file;
  });
  const mixedActual = photoImportDeclaration(
    mixedFiles,
    "/",
    undefined,
    undefined,
    new Map([[mixedFiles[0], "f".repeat(64)]]),
  );
  expect(utf8ToBytes(JSON.stringify(mixedActual)).byteLength).toBeLessThan(limit);
  const mixedPreflight = photoImportDeclaration(mixedFiles, "/");
  expect(utf8ToBytes(JSON.stringify(mixedPreflight)).byteLength).toBe(
    utf8ToBytes(JSON.stringify(mixedActual)).byteLength,
  );
});
