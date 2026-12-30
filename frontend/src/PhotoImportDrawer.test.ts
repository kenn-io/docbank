import * as actions from "./action-events.js";
import { Blob as NodeBlob, File as NodeFile } from "node:buffer";
import { locks } from "node:worker_threads";
import { beforeEach, afterEach, expect, it, vi } from "vite-plus/test";
import { tick } from "svelte";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/svelte";
import { photoSelectionFiles as files } from "./photo-test-fixtures.js";
import PhotoImportDrawer from "./PhotoImportDrawer.svelte";
import { getToasts } from "./toast.svelte.js";
import { APIError } from "./api-transport.js";
import {
  UploadChannelError,
  type PhotoImportTransport,
  type PhotoGroupReceipt,
  type TransferProgress,
} from "./upload.js";

const declarations = vi.hoisted(() => vi.fn());
vi.mock("./upload.js", async (importOriginal) => {
  const actual = await importOriginal<typeof import("./upload.js")>();
  return {
    ...actual,
    photoImportDeclaration: (...args: Parameters<typeof actual.photoImportDeclaration>) => {
      declarations();
      return actual.photoImportDeclaration(...args);
    },
  };
});

const browserImports = vi.hoisted(() => vi.fn());
vi.mock("./generated/docbank.js", async (importOriginal) => ({
  ...(await importOriginal<typeof import("./generated/docbank.js")>()),
  getBrowserPhotoImport: async (...args: unknown[]) => ({ import: await browserImports(...args) }),
}));
const savedImports = vi.hoisted(
  () => new Map<string, import("./photoImportStorage.js").PhotoImportCheckpoint>(),
);
vi.mock("./photoImportStorage.js", async (importOriginal) => ({
  ...(await importOriginal<typeof import("./photoImportStorage.js")>()),
  photoImportStorage: (vaultID: string) => ({
    async saved() {
      return savedImports.get(vaultID);
    },
    async load() {
      return savedImports.get(vaultID);
    },
    async replace(
      next: import("./photoImportStorage.js").PhotoImportCheckpoint | undefined,
      expected?: import("./photoImportStorage.js").PhotoImportCheckpoint,
    ) {
      const current = savedImports.get(vaultID);
      if (current?.revision !== expected?.revision || current?.sourceID !== expected?.sourceID)
        throw new APIError(
          "Import progress changed in another tab. Close and reopen Add photos.",
          409,
          "checkpoint_changed",
        );
      if (next) savedImports.set(vaultID, next);
      else savedImports.delete(vaultID);
    },
  }),
}));

type Plan = Awaited<ReturnType<PhotoImportTransport["planPhotoImport"]>>;

// A channel whose plan is one new group unless `plan` says otherwise.
function transport(
  plan: Partial<Plan> & { import_id: string },
  uploadPhotoGroup: PhotoImportTransport["uploadPhotoGroup"] = vi.fn(),
): PhotoImportTransport {
  return {
    planPhotoImport: vi.fn().mockResolvedValue({ groups: [[0]], unsupported: [], ...plan }),
    uploadPhotoGroup,
  };
}

// A channel for tests that must not reach, or must not be answered by, the daemon.
const silentTransport = (): PhotoImportTransport => ({
  planPhotoImport: vi.fn(),
  uploadPhotoGroup: vi.fn(),
});

const added = () => vi.fn().mockResolvedValue({ status: "added", asset_id: "photo-1" });

function drawerProps(channel: PhotoImportTransport, vaultID: string, callbacks = {}) {
  return {
    channel,
    vaultID,
    session: "session",
    onclose: vi.fn(),
    oncomplete: vi.fn(),
    onauthfailure: vi.fn(),
    ...callbacks,
  };
}

async function enabled(name = "Choose files") {
  await waitFor(() =>
    expect(screen.getByRole("button", { name })).toHaveProperty("disabled", false),
  );
}

async function chooseFiles(files: File[]) {
  await fireEvent.change(screen.getByLabelText("Choose photo files"), { target: { files } });
}

async function chooseFolder(files: File[]) {
  await fireEvent.change(screen.getByLabelText("Choose photo folder"), { target: { files } });
}

beforeEach(() => {
  savedImports.clear();
  localStorage.clear();
  browserImports.mockReset().mockResolvedValue(null);
  vi.stubGlobal("File", NodeFile);
});

it.each(["conflict", "auth", "abort", "after item failure"])(
  "reports outer Add failures once with exclusions: %s",
  async (outcome) => {
    const failure = vi.spyOn(actions, "reportFailure");
    const telemetry = vi.fn().mockResolvedValue(Response.json({ status: "queued" }));
    vi.stubGlobal("fetch", telemetry);
    const module = await import("./photoImportStorage.js");
    const createStorage = module.photoImportStorage;
    let rejectSaved = false;
    vi.spyOn(module, "photoImportStorage").mockImplementation((id, session) => {
      const storage = createStorage(id, session);
      return {
        ...storage,
        async saved() {
          if (rejectSaved)
            throw outcome === "auth"
              ? new APIError("Session expired", 401, "unauthorized")
              : new DOMException("Canceled", "AbortError");
          return storage.saved();
        },
      };
    });
    const channel: PhotoImportTransport = transport(
      { import_id: "outer", groups: [[0], [1]] },
      vi.fn().mockRejectedValue(new APIError("Upload failed", 500, "internal")),
    );
    const auth = vi.fn();
    render(PhotoImportDrawer, drawerProps(channel, "outer-failure", { onauthfailure: auth }));
    await enabled();
    await chooseFiles(files().slice(0, 2));
    const add = await screen.findByRole("button", { name: "Add 2 groups" });
    const storage = createStorage("outer-failure", "session");
    if (outcome === "conflict" || outcome === "after item failure") {
      const checkpoint = await storage.load();
      const change = () => storage.replace({ ...checkpoint!, revision: "other-tab" }, checkpoint);
      if (outcome === "conflict") await change();
      else
        vi.mocked(channel.uploadPhotoGroup).mockImplementationOnce(async () => {
          await change();
          throw new APIError("Upload failed", 500, "internal");
        });
    } else {
      rejectSaved = true;
    }
    await fireEvent.click(add);
    if (outcome === "auth") await waitFor(() => expect(auth).toHaveBeenCalledOnce());
    else
      await screen.findByText(
        outcome === "abort"
          ? /Canceled/
          : "Import progress changed in another tab. Close and reopen Add photos.",
      );
    expect(failure).toHaveBeenCalledExactlyOnceWith(
      "session",
      "add",
      expect.objectContaining({ name: outcome === "abort" ? "AbortError" : "APIError" }),
    );
    if (outcome === "auth" || outcome === "abort") expect(telemetry).not.toHaveBeenCalled();
    else {
      expect(telemetry).toHaveBeenCalledOnce();
      expect(JSON.parse(telemetry.mock.calls[0][1].body)).toEqual({
        event: "error_shown",
        properties: { surface: "web", kind: "add" },
      });
    }
  },
);

afterEach(() => {
  localStorage.clear();
  vi.unstubAllGlobals();
  cleanup();
  vi.restoreAllMocks();
});

it("keeps restart resume after checkpoint bootstrap retries on a new profile", async () => {
  const module = await import("./photoImportStorage.js");
  const actual = await vi.importActual<typeof module>("./photoImportStorage.js");
  vi.spyOn(module, "photoImportStorage").mockImplementation(actual.photoImportStorage);
  let saved: import("./photoImportStorage.js").PhotoImportCheckpoint | undefined;
  let headers = 0;
  const fetch = vi.fn(async (url: string, options: RequestInit) => {
    if (url.endsWith("/header")) {
      headers++;
      return Response.json({ ready: headers > 1 });
    }
    if (options.method === "PUT") {
      saved = JSON.parse(options.body as string).next;
      return new Response(null, { status: 204 });
    }
    return Response.json({ checkpoint: saved });
  });
  vi.stubGlobal("fetch", fetch);
  const channel: PhotoImportTransport = transport({ import_id: "fresh" });
  render(PhotoImportDrawer, drawerProps(channel, "fresh-profile"));
  await enabled();
  expect(screen.queryByText(/Import progress is not saved in this browser/)).toBeNull();
  await chooseFiles([files()[0]]);
  await screen.findByRole("button", { name: "Add 1 group" });
  expect(saved?.sourceID).toEqual(expect.any(String));
  expect(screen.queryByRole("heading", { name: "Interrupted import found" })).toBeNull();
  expect(screen.queryByText(/Import progress is not saved in this browser/)).toBeNull();
});

it.each(["open", "closed", "competing"] as const)(
  "clears an empty plan without replacing newer progress when the drawer is %s",
  async (state) => {
    const module = await import("./photoImportStorage.js");
    const createStorage = module.photoImportStorage;
    const storage = createStorage("unsupported-vault", "session");
    const original = {
      sourceID: "previous-source",
      revision: "previous-revision",
      destination: "/photos",
      manifestVersion: 2,
      manifestHash: module.photoImportManifest([files()[3]]).digest,
      pickerKind: "files" as const,
    };
    await storage.replace(original);
    let removal: Promise<void> | undefined;
    vi.spyOn(module, "photoImportStorage").mockImplementation((id) => {
      const current = createStorage(id, "session");
      return {
        ...current,
        replace(next, expected) {
          const result = current.replace(next, expected);
          if (!next) removal = result;
          return result;
        },
      };
    });
    let finishPlan!: (plan: Awaited<ReturnType<PhotoImportTransport["planPhotoImport"]>>) => void;
    const channel: PhotoImportTransport = {
      planPhotoImport: vi
        .fn<PhotoImportTransport["planPhotoImport"]>()
        .mockImplementationOnce(() => new Promise((resolve) => (finishPlan = resolve)))
        .mockResolvedValueOnce({ import_id: "supported", groups: [[0]], unsupported: [] }),
      uploadPhotoGroup: vi.fn(),
    };
    const view = render(PhotoImportDrawer, drawerProps(channel, "unsupported-vault"));
    await screen.findByRole("button", { name: "Choose the same files…" });
    await fireEvent.click(screen.getByRole("button", { name: "Choose the same files…" }));
    await chooseFiles([files()[3]]);
    await waitFor(() => expect(finishPlan).toBeDefined());

    if (state !== "open") await view.unmount();
    const newer = { ...original, sourceID: "other-source", revision: "other-revision" };
    if (state === "competing") await storage.replace(newer, original);
    finishPlan({
      import_id: "unsupported",
      groups: [],
      unsupported: [0],
      skip_reasons: { 0: "Unsupported type" },
    });
    if (state === "competing") {
      await waitFor(() => expect(removal).toBeDefined());
      await expect(removal).rejects.toThrow("Import progress changed in another tab");
      expect(await storage.load()).toEqual(newer);
    } else if (state === "closed") {
      await waitFor(async () => expect(await storage.saved()).toBeUndefined());
    } else {
      await screen.findByText("Unsupported type");
      expect(await storage.saved()).toBeUndefined();
      await chooseFiles([files()[0]]);
      await screen.findByRole("button", { name: "Add 1 group" });
      expect(screen.queryByRole("dialog", { name: "Replace the unfinished import?" })).toBeNull();
      expect(channel.planPhotoImport).toHaveBeenCalledTimes(2);
    }
    if (state !== "open") expect(channel.uploadPhotoGroup).not.toHaveBeenCalled();
  },
);

it.each([false, true])(
  "uses the plan, uploads groups in order, reports totals, and refreshes once: skipped=%s",
  async (skipped) => {
    const action = vi.spyOn(actions, "reportAction").mockImplementation(() => {});
    const failure = vi.spyOn(actions, "reportFailure").mockImplementation(() => {});
    const selected = files();
    const channel: PhotoImportTransport = transport(
      {
        import_id: "import-1",
        groups: [[0, 1], [2]],
        unsupported: [3],
        skip_reasons: { 3: "Unsupported type" },
      },
      vi.fn().mockImplementation(async (_importID, groupIndex, _group, _signal, progress) => {
        progress("hashing", { processed: 0, total: 7 });
        progress("uploading", { processed: 7, total: 7 });
        return {
          status: skipped || groupIndex === 1 ? "skipped" : "added",
          asset_id: "photo-1",
        };
      }),
    );
    const complete = vi.fn();
    render(PhotoImportDrawer, drawerProps(channel, "vault-test", { oncomplete: complete }));
    await enabled();
    await chooseFolder(selected);
    await fireEvent.click(await screen.findByRole("button", { name: "Add 2 groups" }));
    await waitFor(() => expect(complete).toHaveBeenCalledOnce());
    expect(failure).not.toHaveBeenCalled();
    if (skipped) {
      expect(action).not.toHaveBeenCalled();
      return;
    }
    expect(action).toHaveBeenCalledExactlyOnceWith("session", "document_added");
    expect(channel.planPhotoImport).toHaveBeenCalledWith(
      selected,
      "/",
      expect.any(String),
      expect.any(AbortSignal),
      expect.any(Function),
    );
    expect(channel.uploadPhotoGroup).toHaveBeenNthCalledWith(
      1,
      "import-1",
      0,
      selected.slice(0, 2),
      expect.any(AbortSignal),
      expect.any(Function),
      ["", ""],
    );
    expect(channel.uploadPhotoGroup).toHaveBeenNthCalledWith(
      2,
      "import-1",
      1,
      [selected[2]],
      expect.any(AbortSignal),
      expect.any(Function),
      [""],
    );
    expect(screen.getByText("Added: 1")).toBeTruthy();
    expect(screen.getByText("Already in vault: 1")).toBeTruthy();
    expect(screen.getByText("Skipped: 1")).toBeTruthy();
    expect(screen.getByText("Unsupported type")).toBeTruthy();
    expect(screen.getByText("notes.txt")).toBeTruthy();
  },
);

it("starts a new shoot's first group after reading only that group's files", async () => {
  const selected = files();
  const reads = selected.map((file) => vi.spyOn(file, "slice"));
  const readCounts = () => reads.map((read) => read.mock.calls.length);
  let readsAtUpload: number[] | undefined;
  let hashesAtUpload: string[] | undefined;
  const channel: PhotoImportTransport = transport(
    {
      import_id: "new-shoot",
      groups: [[0, 1], [2]],
      unsupported: [3],
      skip_reasons: { 3: "Unsupported type" },
    },
    vi.fn().mockImplementation(async (_id, _group, _files, _signal, _p, hashes) => {
      readsAtUpload ??= readCounts();
      hashesAtUpload ??= [...hashes];
      return { status: "added", asset_id: "photo-1" };
    }),
  );
  render(PhotoImportDrawer, drawerProps(channel, "vault-new-shoot"));
  await enabled();
  await chooseFolder(selected);
  await fireEvent.click(await screen.findByRole("button", { name: "Add 2 groups" }));
  await waitFor(() => expect(channel.uploadPhotoGroup).toHaveBeenCalledTimes(2));
  expect(readsAtUpload).toEqual([0, 0, 0, 0]);
  expect(hashesAtUpload).toEqual(["", ""]);
});

it("shows Hashing only while the files the server asked for are read", async () => {
  const selected = [files()[0]];
  let report!: (progress: TransferProgress) => void;
  let finish!: (plan: Awaited<ReturnType<PhotoImportTransport["planPhotoImport"]>>) => void;
  const channel: PhotoImportTransport = {
    planPhotoImport: vi.fn().mockImplementation(
      (_files, _destination, _source, _signal, onprogress) =>
        new Promise((resolve) => {
          report = onprogress;
          finish = resolve;
        }),
    ),
    uploadPhotoGroup: vi.fn().mockResolvedValue({ status: "added", asset_id: "photo-1" }),
  };
  render(PhotoImportDrawer, drawerProps(channel, "vault-hashing"));
  await enabled();
  await chooseFiles(selected);
  await screen.findByText("Planning");
  report({ processed: 1, total: 3 });
  await screen.findByText("Hashing");
  expect(screen.getByRole("progressbar", { name: "Hashing" })).toHaveProperty("value", 1);
  finish({
    import_id: "continued",
    groups: [[0]],
    unsupported: [],
    hashes: new Map([[selected[0], "a".repeat(64)]]),
  });
  await screen.findByRole("button", { name: "Add 1 group" });
  expect(screen.queryByText("Hashing")).toBeNull();
  await fireEvent.click(screen.getByRole("button", { name: "Add 1 group" }));
  await waitFor(() => expect(channel.uploadPhotoGroup).toHaveBeenCalledOnce());
  expect(vi.mocked(channel.uploadPhotoGroup).mock.calls[0]![5]).toEqual(["a".repeat(64)]);
});

it("checks the declaration limits once per selection", async () => {
  const channel: PhotoImportTransport = transport({ import_id: "once" });
  render(PhotoImportDrawer, drawerProps(channel, "vault-once"));
  await enabled();
  declarations.mockClear();
  await chooseFiles([files()[0]]);
  await screen.findByRole("button", { name: "Add 1 group" });
  expect(declarations).toHaveBeenCalledOnce();
});

it("stops after the current group when cancelled", async () => {
  let finish!: (receipt: PhotoGroupReceipt) => void;
  let signal!: AbortSignal;
  const channel: PhotoImportTransport = transport(
    { import_id: "import-1", groups: [[0, 1], [2]], unsupported: [3] },
    vi.fn().mockImplementation((_importID, _destination, _group, active) => {
      signal = active;
      return new Promise((resolve) => (finish = resolve));
    }),
  );
  const complete = vi.fn();
  render(PhotoImportDrawer, drawerProps(channel, "vault-test", { oncomplete: complete }));
  await enabled();
  await chooseFiles(files());
  await fireEvent.click(await screen.findByRole("button", { name: "Add 2 groups" }));
  await waitFor(() => expect(channel.uploadPhotoGroup).toHaveBeenCalledOnce());
  await fireEvent.click(await screen.findByRole("button", { name: "Stop after this group" }));
  await waitFor(() => expect(signal).toBeDefined());
  expect(signal.aborted).toBe(false);
  finish({ status: "added", asset_id: "photo-1" });
  await waitFor(() => expect(complete).toHaveBeenCalledOnce());
  expect(channel.uploadPhotoGroup).toHaveBeenCalledOnce();
  expect(screen.getByRole("button", { name: "Add 1 group" })).toBeTruthy();
});

it("reports ambiguous and failed groups and uses the chosen destination", async () => {
  const failure = vi.spyOn(actions, "reportFailure").mockImplementation(() => {});
  const selected = [
    files()[0],
    files()[1],
    new File(["raw-a"], "movie.ARW"),
    new File(["raw-b"], "movie.CR2"),
    files()[3],
  ];
  const channel: PhotoImportTransport = transport(
    {
      import_id: "import-1",
      groups: [
        [0, 1],
        [2, 3],
      ],
      unsupported: [4],
    },
    vi
      .fn()
      .mockRejectedValueOnce(new APIError("Hash mismatch", 422, "validation"))
      .mockResolvedValueOnce({ status: "ambiguous", asset_id: "", reason: "multiple_raw" }),
  );
  const complete = vi.fn();
  render(PhotoImportDrawer, drawerProps(channel, "vault-test", { oncomplete: complete }));
  await fireEvent.input(screen.getByLabelText("Destination"), { target: { value: "/photos" } });
  await enabled();
  await chooseFiles(selected);
  const destination = screen.getByLabelText<HTMLInputElement>("Destination");
  await fireEvent.click(await screen.findByRole("button", { name: "Add 2 groups" }));
  await waitFor(() => expect(complete).toHaveBeenCalledOnce());
  expect(destination.disabled).toBe(true);
  expect(screen.getByText("Multiple RAW files share this name.")).toBeTruthy();
  expect(screen.getByText("Ambiguous: 1")).toBeTruthy();
  expect(screen.getByText("Failed: 1")).toBeTruthy();
  expect(screen.getByText("Hash mismatch")).toBeTruthy();
  expect(failure).toHaveBeenCalledExactlyOnceWith(
    "session",
    "add",
    expect.objectContaining({ message: "Hash mismatch" }),
  );
  expect(channel.planPhotoImport).toHaveBeenCalledWith(
    expect.any(Array),
    "/photos",
    expect.any(String),
    expect.any(AbortSignal),
    expect.any(Function),
  );
  vi.mocked(channel.uploadPhotoGroup).mockResolvedValueOnce({
    status: "added",
    asset_id: "retried",
  });
  await fireEvent.click(screen.getByRole("button", { name: "Add 1 group" }));
  await waitFor(() => expect(complete).toHaveBeenCalledTimes(2));
  expect(channel.uploadPhotoGroup).toHaveBeenCalledTimes(3);
  expect(vi.mocked(channel.uploadPhotoGroup).mock.calls.map((call) => call[1])).toEqual([0, 1, 0]);
  expect(screen.queryByText("Hash mismatch")).toBeNull();
  expect(screen.queryByText(/^Failed/)).toBeNull();
  expect(screen.getByText("Added: 1")).toBeTruthy();
  expect(channel.uploadPhotoGroup).toHaveBeenCalledWith(
    "import-1",
    0,
    expect.any(Array),
    expect.any(AbortSignal),
    expect.any(Function),
    ["", ""],
  );
});

it.each([
  {
    name: "channel failure",
    cause: new UploadChannelError("Channel ended"),
    submitted: false,
    disabledReason: undefined,
    completed: 0,
  },
  {
    name: "removed destination",
    cause: new APIError("Destination removed", 404, "not_found"),
    submitted: true,
    disabledReason: undefined,
    completed: 1,
  },
  {
    name: "storage full after channel loss",
    cause: new APIError("Vault storage is full", 507, "storage_full"),
    submitted: false,
    disabledReason: "The verified upload channel ended.",
    completed: 0,
  },
])("stops the queue on $name", async ({ cause, submitted, disabledReason, completed }) => {
  const channel: PhotoImportTransport = transport({
    import_id: "import-1",
    groups: [[0, 1], [2]],
    unsupported: [3],
  });
  const authfailure = vi.fn();
  const complete = vi.fn();
  let view: ReturnType<typeof render>;
  channel.uploadPhotoGroup = vi
    .fn()
    .mockImplementation(async (_id, _index, group, _signal, progress) => {
      if (submitted) {
        const total = group.reduce((sum: number, file: File) => sum + file.size, 0);
        progress("uploading", { processed: total, total, submitted: true });
      }
      if (disabledReason) await view.rerender({ disabledReason });
      throw cause;
    });
  view = render(
    PhotoImportDrawer,
    drawerProps(channel, "vault-test", { oncomplete: complete, onauthfailure: authfailure }),
  );
  await enabled();
  await chooseFiles(files());
  await fireEvent.click(await screen.findByRole("button", { name: "Add 2 groups" }));
  await screen.findByText(cause.message);
  expect(channel.uploadPhotoGroup).toHaveBeenCalledOnce();
  expect(complete).toHaveBeenCalledTimes(completed);
  expect(authfailure).not.toHaveBeenCalled();
  if (cause instanceof APIError && cause.status === 507)
    expect(screen.getByText("Failed: 1")).toBeTruthy();
});

it.each([3, 0])(
  "marks a lost receipt unconfirmed and refreshes after submitting %s bytes",
  async (size) => {
    const channel: PhotoImportTransport = transport({ import_id: "import-1" });
    const complete = vi.fn();
    let view: ReturnType<typeof render> | undefined;
    channel.uploadPhotoGroup = vi.fn(async (_id, _destination, _group, _signal, progress) => {
      progress("uploading", {
        processed: size,
        total: size,
        submitted: size === 0 ? true : undefined,
      });
      await view?.rerender({ disabledReason: "The verified upload channel ended." });
      throw new UploadChannelError("Channel ended");
    });
    view = render(PhotoImportDrawer, drawerProps(channel, "vault-test", { oncomplete: complete }));
    await enabled();
    await chooseFiles([new File([new Uint8Array(size)], "empty.JPG")]);
    await fireEvent.click(await screen.findByRole("button", { name: "Add 1 group" }));
    await waitFor(() => expect(complete).toHaveBeenCalledOnce());
    expect(screen.getByText("Unconfirmed: 1")).toBeTruthy();
    expect(screen.queryByText("Keep this tab open until the import finishes.")).toBeNull();
    expect(screen.getByText("The verified upload channel ended.")).toBeTruthy();
    expect(
      screen.getByText("Outcome unknown. The vault is checked before this group is sent again."),
    ).toBeTruthy();
  },
);

it.each([false, true])(
  "replans after editing a destination (closed during plan: %s)",
  async (closed) => {
    const channel: PhotoImportTransport = {
      planPhotoImport: vi
        .fn()
        .mockRejectedValueOnce(new APIError("Invalid destination", 422, "invalid_name"))
        .mockResolvedValue({ import_id: "fixed", groups: [[0]], unsupported: [] }),
      uploadPhotoGroup: vi.fn(),
    };
    const view = render(PhotoImportDrawer, drawerProps(channel, "vault-test"));
    const selected = [files()[0]];
    await fireEvent.input(screen.getByLabelText("Destination"), { target: { value: "/bad/." } });
    await enabled();
    await chooseFiles(selected);
    await screen.findByText("Invalid destination");
    expect(channel.uploadPhotoGroup).not.toHaveBeenCalled();
    await fireEvent.input(screen.getByLabelText("Destination"), { target: { value: "/photos" } });
    await fireEvent.change(screen.getByLabelText("Destination"));
    await screen.findByRole("button", { name: "Add 1 group" });
    expect(channel.planPhotoImport).toHaveBeenLastCalledWith(
      selected,
      "/photos",
      expect.any(String),
      expect.any(AbortSignal),
      expect.any(Function),
    );
    expect(channel.uploadPhotoGroup).not.toHaveBeenCalled();
    let finishPlan!: (plan: Awaited<ReturnType<PhotoImportTransport["planPhotoImport"]>>) => void;
    vi.mocked(channel.planPhotoImport).mockImplementationOnce(
      () => new Promise((resolve) => (finishPlan = resolve)),
    );
    vi.mocked(channel.uploadPhotoGroup).mockResolvedValue({ status: "added", asset_id: "photo-1" });
    await fireEvent.input(screen.getByLabelText("Destination"), { target: { value: "/trips" } });
    await fireEvent.change(screen.getByLabelText("Destination"));
    await screen.findByText("Planning");
    expect(screen.queryByRole("button", { name: /^Add \d+ groups?$/ })).toBeNull();
    await waitFor(() =>
      expect(channel.planPhotoImport).toHaveBeenLastCalledWith(
        selected,
        "/trips",
        expect.any(String),
        expect.any(AbortSignal),
        expect.any(Function),
      ),
    );
    expect(channel.uploadPhotoGroup).not.toHaveBeenCalled();
    if (closed) await view.unmount();
    finishPlan({ import_id: "second", groups: [[0]], unsupported: [] });
    if (closed) {
      await tick();
      await tick();
      expect(channel.uploadPhotoGroup).not.toHaveBeenCalled();
      return;
    }
    await fireEvent.click(await screen.findByRole("button", { name: "Add 1 group" }));
    await waitFor(() => expect(channel.uploadPhotoGroup).toHaveBeenCalledOnce());
    expect(channel.uploadPhotoGroup).toHaveBeenCalledWith(
      "second",
      0,
      selected,
      expect.any(AbortSignal),
      expect.any(Function),
      [""],
    );
  },
);

it("offers the groups again when a rejected destination is changed back", async () => {
  const channel: PhotoImportTransport = transport({ import_id: "import-1" });
  render(PhotoImportDrawer, drawerProps(channel, "vault-test"));
  const destination = screen.getByLabelText("Destination");
  await fireEvent.input(destination, { target: { value: "/photos" } });
  await enabled();
  await chooseFiles([files()[0]]);
  await screen.findByRole("button", { name: "Add 1 group" });
  vi.mocked(channel.planPhotoImport).mockRejectedValueOnce(
    new APIError("Invalid destination", 422, "invalid_name"),
  );
  await fireEvent.input(destination, { target: { value: "/bad/." } });
  await fireEvent.change(destination);
  await screen.findByText("Invalid destination");
  await fireEvent.input(destination, { target: { value: "/photos" } });
  await fireEvent.change(destination);
  await screen.findByRole("button", { name: "Add 1 group" });
  expect(screen.queryByText("Invalid destination")).toBeNull();
});

it.each(["Escape", "Cancel"])(
  "keeps Stop after this group when %s answers a close",
  async (answer) => {
    let finish!: (receipt: PhotoGroupReceipt) => void;
    const upload = vi
      .fn()
      .mockResolvedValue({ status: "added", asset_id: "photo-2" })
      .mockImplementationOnce(() => new Promise((resolve) => (finish = resolve)));
    const channel: PhotoImportTransport = transport(
      { import_id: "import-1", groups: [[0], [2]] },
      upload,
    );
    const complete = vi.fn();
    render(PhotoImportDrawer, drawerProps(channel, "vault-test", { oncomplete: complete }));
    await enabled();
    await chooseFiles(files());
    await fireEvent.click(await screen.findByRole("button", { name: "Add 2 groups" }));
    await waitFor(() => expect(upload).toHaveBeenCalledOnce());
    await fireEvent.click(screen.getByRole("button", { name: "Stop after this group" }));
    await fireEvent.click(screen.getByRole("button", { name: "Close add photos" }));
    await screen.findByRole("dialog", { name: "Stop importing 2 remaining groups?" });
    if (answer === "Escape") await fireEvent.keyDown(document.body, { key: "Escape" });
    else await fireEvent.click(screen.getByRole("button", { name: answer }));
    await waitFor(() =>
      expect(screen.queryByRole("dialog", { name: /^Stop importing/ })).toBeNull(),
    );
    finish({ status: "added", asset_id: "photo-1" });
    await waitFor(() => expect(complete).toHaveBeenCalledOnce());
    expect(upload).toHaveBeenCalledOnce();
  },
);

it("cancels a group when the drawer closes before sending bytes", async () => {
  const complete = vi.fn();
  const channel: PhotoImportTransport = transport(
    { import_id: "import-1" },
    vi.fn().mockImplementation(
      (_id, _index, _group, signal, progress) =>
        new Promise((_resolve, reject) => {
          progress("uploading", { processed: 0, total: 3 });
          signal.addEventListener("abort", () =>
            reject(new DOMException("Canceled", "AbortError")),
          );
        }),
    ),
  );
  const view = render(
    PhotoImportDrawer,
    drawerProps(channel, "vault-test", { oncomplete: complete }),
  );
  await enabled();
  await chooseFiles([files()[0]]);
  await fireEvent.click(await screen.findByRole("button", { name: "Add 1 group" }));
  view.unmount();
  await waitFor(() =>
    expect(vi.mocked(channel.uploadPhotoGroup).mock.calls[0][3].aborted).toBe(true),
  );
  expect(complete).not.toHaveBeenCalled();
});

it("asks before closing stops a running import", async () => {
  let signal!: AbortSignal;
  const channel: PhotoImportTransport = transport(
    { import_id: "import-1", groups: [[0], [2]] },
    vi.fn().mockImplementation(
      (_id, _index, _group, active: AbortSignal) =>
        new Promise((_resolve, reject) => {
          signal = active;
          active.addEventListener("abort", () =>
            reject(new DOMException("Canceled", "AbortError")),
          );
        }),
    ),
  );
  const close = vi.fn();
  render(PhotoImportDrawer, drawerProps(channel, "vault-test", { onclose: close }));
  await enabled();
  await chooseFiles(files());
  await fireEvent.click(await screen.findByRole("button", { name: "Add 2 groups" }));
  await waitFor(() => expect(channel.uploadPhotoGroup).toHaveBeenCalledOnce());

  await fireEvent.click(screen.getByRole("button", { name: "Close add photos" }));
  await fireEvent.click(await screen.findByRole("button", { name: "Keep importing" }));
  expect(signal.aborted).toBe(false);
  expect(close).not.toHaveBeenCalled();

  await fireEvent.keyDown(document.body, { key: "Escape" });
  await screen.findByRole("dialog", { name: "Stop importing 2 remaining groups?" });
  await fireEvent.click(screen.getByRole("button", { name: "Stop import" }));
  await waitFor(() => expect(close).toHaveBeenCalledOnce());
  expect(signal.aborted).toBe(true);
  expect(getToasts().map((toast) => toast.message)).toContain(
    "Import stopped. 2 groups were not added.",
  );
});

it("keeps the question current, and the selection fixed while a stopped import refreshes", async () => {
  vi.spyOn(actions, "reportFailure").mockImplementation(() => {});
  let finish!: (receipt: PhotoGroupReceipt) => void;
  const channel: PhotoImportTransport = transport(
    { import_id: "import-1", groups: [[0], [2]] },
    vi.fn().mockImplementation(
      (_id, _index, _group, active: AbortSignal, progress) =>
        new Promise((resolve, reject) => {
          finish = resolve;
          progress("uploading", { processed: 1, total: 3 });
          active.addEventListener("abort", () =>
            reject(new DOMException("Canceled", "AbortError")),
          );
        }),
    ),
  );
  let refreshed!: () => void;
  const complete = vi.fn(() => new Promise<void>((resolve) => (refreshed = resolve)));
  const close = vi.fn();
  render(
    PhotoImportDrawer,
    drawerProps(channel, "vault-test", { onclose: close, oncomplete: complete }),
  );
  await enabled();
  await chooseFiles(files());
  await fireEvent.click(await screen.findByRole("button", { name: "Add 2 groups" }));
  await waitFor(() => expect(channel.uploadPhotoGroup).toHaveBeenCalledOnce());
  await fireEvent.click(screen.getByRole("button", { name: "Close add photos" }));
  await screen.findByRole("dialog", { name: "Stop importing 2 remaining groups?" });

  finish({ status: "added", asset_id: "photo-1" });
  await screen.findByRole("dialog", { name: "Stop importing 1 remaining group?" });
  await waitFor(() => expect(channel.uploadPhotoGroup).toHaveBeenCalledTimes(2));
  await fireEvent.click(screen.getByRole("button", { name: "Stop import" }));
  await waitFor(() => expect(complete).toHaveBeenCalledOnce());

  for (const name of [/^Add \d+ groups?$/, "Choose files", "Stop after this group"])
    expect((screen.getByRole("button", { name }) as HTMLButtonElement).disabled).toBe(true);
  refreshed();
  await waitFor(() => expect(close).toHaveBeenCalledOnce());
  expect(getToasts().map((toast) => toast.message)).toContain(
    "Import stopped. 1 group could not be confirmed.",
  );
});

it("shows a library refresh failure", async () => {
  const channel: PhotoImportTransport = transport({ import_id: "import-1" }, added());
  const authfailure = vi.fn();
  render(
    PhotoImportDrawer,
    drawerProps(channel, "vault-test", {
      oncomplete: vi.fn().mockRejectedValue(new APIError("Session expired", 401, "unauthorized")),
      onauthfailure: authfailure,
    }),
  );
  await enabled();
  await chooseFiles(files());
  await fireEvent.click(await screen.findByRole("button", { name: "Add 1 group" }));
  expect((await screen.findByRole("alert")).textContent).toBe("Session expired");
  expect(authfailure).toHaveBeenCalledOnce();
});

it("resumes an interrupted folder with its original source on a fresh channel", async () => {
  const selected = files();
  for (const file of selected)
    Object.defineProperty(file, "webkitRelativePath", { value: `Trip/${file.name}` });
  const sources: string[] = [];
  const channel = {
    planPhotoImport: vi.fn(async (_files: File[], _destination: string, sourceID: string) => {
      sources.push(sourceID);
      return { import_id: `plan-${sources.length}`, groups: [[0], [1], [2]], unsupported: [3] };
    }),
    uploadPhotoGroup: vi.fn(
      async (
        _plan: string,
        group: number,
        _files: File[],
        _signal: AbortSignal,
        progress: Function,
      ) => {
        progress("uploading", { processed: 1, total: 1 });
        if (group === 1 && sources.length === 1) throw new UploadChannelError("Disconnected");
        return { status: "added" as const, asset_id: `asset-${group}` };
      },
    ),
  };
  const props = drawerProps(channel, "vault-resume");
  render(PhotoImportDrawer, props);
  await enabled();
  await chooseFolder(selected);
  await fireEvent.click(await screen.findByRole("button", { name: "Add 3 groups" }));
  await screen.findByText("Unconfirmed: 1");
  cleanup();
  const freshChannel = {
    ...channel,
    planPhotoImport: vi.fn(channel.planPhotoImport),
    uploadPhotoGroup: vi.fn(channel.uploadPhotoGroup),
  };
  render(PhotoImportDrawer, { ...props, channel: freshChannel });
  const folderPicker = vi.spyOn(
    screen.getByLabelText<HTMLInputElement>("Choose photo folder"),
    "click",
  );
  await fireEvent.input(screen.getByLabelText("Destination"), {
    target: { value: "/photos" },
  });
  await fireEvent.click(await screen.findByRole("button", { name: "Choose the same folder…" }));
  expect(folderPicker).toHaveBeenCalledOnce();
  await chooseFolder(selected);
  await fireEvent.click(await screen.findByRole("button", { name: "Add 3 remaining groups" }));
  await screen.findByText("Added: 3");
  expect(sources[0]).toBeTruthy();
  expect(sources[1]).toBe(sources[0]);
  cleanup();
  render(PhotoImportDrawer, props);
  await enabled();
  await chooseFolder(selected);
  await screen.findByRole("button", { name: "Add 3 groups" });
  expect(sources[2]).not.toBe(sources[0]);
});

it.each(["content", "destination"])(
  "refuses a resumed folder with changed %s and keeps the checkpoint",
  async (change) => {
    const { photoImportStorage } = await import("./photoImportStorage.js");
    const { photoImportManifest } = await import("./photoImportStorage.js");
    const selected = [files()[0]];
    const checkpoint = {
      sourceID: "source-a",
      revision: "first",
      destination: "/photos",
      manifestVersion: 2,
      manifestHash: photoImportManifest(selected).digest,
      pickerKind: "folder" as const,
    };
    const storage = photoImportStorage("vault-mismatch", "session");
    await storage.replace(checkpoint);
    const channel: PhotoImportTransport = silentTransport();
    render(PhotoImportDrawer, drawerProps(channel, "vault-mismatch"));
    await fireEvent.click(await screen.findByRole("button", { name: "Choose the same folder…" }));
    if (change === "destination")
      await fireEvent.input(screen.getByLabelText("Destination"), {
        target: { value: "/other" },
      });
    const changed =
      change === "content"
        ? new File(["bad!"], selected[0].name, { lastModified: selected[0].lastModified })
        : selected[0];
    await chooseFolder([changed]);
    await screen.findByText(/These files or destination differ/);
    expect(channel.planPhotoImport).not.toHaveBeenCalled();
    expect(channel.uploadPhotoGroup).not.toHaveBeenCalled();
    expect(await storage.load()).toEqual(checkpoint);
  },
);

it.each([
  {
    name: "storage fails on load",
    loadError: new APIError("Storage unavailable", 500, "checkpoint_storage"),
    replaceError: new APIError("Storage unavailable", 500, "checkpoint_storage"),
    allowImport: true,
  },
  {
    name: "storage fails on replace",
    loadError: undefined,
    replaceError: new APIError("Storage unavailable", 500, "checkpoint_storage"),
    allowImport: true,
  },
  {
    name: "profile cookie is missing",
    loadError: new APIError("Allow cookies", 409, "checkpoint_cookie"),
    replaceError: new APIError("Allow cookies", 409, "checkpoint_cookie"),
    allowImport: true,
  },
  {
    name: "load is unauthorized",
    loadError: new APIError("unauthorized", 401, "unauthorized"),
    replaceError: undefined,
    allowImport: false,
  },
  {
    name: "load has an invalid format",
    loadError: new APIError("checkpoint_format", 409, "checkpoint_format"),
    replaceError: undefined,
    allowImport: false,
  },
  {
    name: "replace is unauthorized",
    loadError: undefined,
    replaceError: new APIError("unauthorized", 401, "unauthorized"),
    allowImport: false,
  },
  {
    name: "replace has an invalid format",
    loadError: undefined,
    replaceError: new APIError("checkpoint_format", 409, "checkpoint_format"),
    allowImport: false,
  },
])("handles checkpoint failure when $name", async ({ loadError, replaceError, allowImport }) => {
  const module = await import("./photoImportStorage.js");
  const createStorage = module.photoImportStorage;
  vi.spyOn(module, "photoImportStorage").mockImplementation((id, session) => ({
    ...createStorage(id, session),
    ...(loadError ? { load: async () => Promise.reject(loadError) } : {}),
    ...(replaceError ? { replace: async () => Promise.reject(replaceError) } : {}),
  }));
  const channel: PhotoImportTransport = transport({ import_id: "checkpoint-case" }, added());
  const auth = vi.fn();
  const complete = vi.fn();
  render(
    PhotoImportDrawer,
    drawerProps(channel, "checkpoint-case", { oncomplete: complete, onauthfailure: auth }),
  );
  if (loadError && !allowImport) {
    await screen.findByText(loadError.message);
    expect(channel.planPhotoImport).not.toHaveBeenCalled();
    expect(channel.uploadPhotoGroup).not.toHaveBeenCalled();
    expect(auth).toHaveBeenCalledTimes(loadError.status === 401 ? 1 : 0);
    return;
  }
  if (loadError) await screen.findByText(/Import progress is not saved in this browser/);
  await enabled();
  const selected = [files()[0]];
  await chooseFiles(selected);
  if (!allowImport) {
    await screen.findByText((replaceError ?? loadError)!.message);
    expect(channel.planPhotoImport).toHaveBeenCalledOnce();
    expect(channel.uploadPhotoGroup).not.toHaveBeenCalled();
    expect(auth).toHaveBeenCalledTimes(replaceError?.status === 401 ? 1 : 0);
    return;
  }
  await waitFor(() =>
    expect(channel.planPhotoImport).toHaveBeenCalledWith(
      selected,
      "/",
      expect.any(String),
      expect.any(AbortSignal),
      expect.any(Function),
    ),
  );
  await screen.findByText(/Import progress is not saved in this browser/);
  await fireEvent.click(await screen.findByRole("button", { name: "Add 1 group" }));
  await waitFor(() => expect(complete).toHaveBeenCalledOnce());
  expect(channel.uploadPhotoGroup).toHaveBeenCalledWith(
    "checkpoint-case",
    0,
    selected,
    expect.any(AbortSignal),
    expect.any(Function),
    expect.any(Array),
  );
  expect(auth).not.toHaveBeenCalled();
  expect(savedImports.has("checkpoint-case")).toBe(false);
});

it("rejects too many files before reading them or replacing saved progress", async () => {
  const selected = Array.from({ length: 32769 }, (_, index) => new File(["photo"], `${index}.jpg`));
  const reads = vi.spyOn(NodeBlob.prototype, "arrayBuffer");
  const module = await import("./photoImportStorage.js");
  const createStorage = module.photoImportStorage;
  const checkpoint = {
    sourceID: "20000000-0000-4000-8000-000000000001",
    revision: "30000000-0000-4000-8000-000000000001",
    destination: "/photos",
    manifestVersion: 2,
    manifestHash: "a".repeat(64),
    pickerKind: "folder" as const,
  };
  const storage = createStorage("vault-limit", "session");
  await storage.replace(checkpoint);
  const replace = vi.fn(storage.replace);
  vi.spyOn(module, "photoImportStorage").mockImplementation((id, session) => ({
    ...createStorage(id, session),
    replace,
  }));
  const channel: PhotoImportTransport = silentTransport();
  render(PhotoImportDrawer, drawerProps(channel, "vault-limit"));
  await fireEvent.click(await screen.findByRole("button", { name: "Choose the same folder…" }));
  await chooseFolder(selected);
  expect(screen.queryByRole("dialog", { name: "Replace the unfinished import?" })).toBeNull();
  await screen.findByText(/Choose fewer files/, {}, { timeout: 10000 });
  expect.soft(reads.mock.calls.length).toBe(0);
  expect.soft(replace.mock.calls.length).toBe(0);
  expect.soft(await storage.load()).toEqual(checkpoint);
}, 15000);

it("keeps the selection for retry when saving conflicts after planning", async () => {
  const module = await import("./photoImportStorage.js");
  const createStorage = module.photoImportStorage;
  const replace = vi
    .fn()
    .mockRejectedValueOnce(new APIError("Import changed", 409, "checkpoint_changed"));
  vi.spyOn(module, "photoImportStorage").mockImplementation((id, session) => ({
    ...createStorage(id, session),
    replace,
  }));
  const channel: PhotoImportTransport = transport({ import_id: "retry" });
  render(PhotoImportDrawer, drawerProps(channel, "vault-save"));
  await enabled();
  const selected = [files()[0]];
  await chooseFiles(selected);
  await screen.findByText("Import changed");
  expect(channel.planPhotoImport).toHaveBeenCalledOnce();
  expect(channel.uploadPhotoGroup).not.toHaveBeenCalled();
  replace.mockResolvedValue(undefined);
  await fireEvent.input(screen.getByRole("textbox", { name: "Destination" }), {
    target: { value: "/retry" },
  });
  await fireEvent.change(screen.getByRole("textbox", { name: "Destination" }), {
    target: { value: "/retry" },
  });
  await screen.findByRole("button", { name: "Add 1 group" });
  expect(channel.planPhotoImport).toHaveBeenCalledWith(
    selected,
    "/retry",
    expect.any(String),
    expect.any(AbortSignal),
    expect.any(Function),
  );
});

it("loads a checkpoint when the vault identity arrives and routes Resume to files", async () => {
  const { photoImportStorage, photoImportManifest } = await import("./photoImportStorage.js");
  const selected = [files()[0]];
  const checkpoint = {
    sourceID: "source-flat",
    revision: "saved",
    destination: "/photos",
    manifestVersion: 2,
    manifestHash: photoImportManifest(selected).digest,
    pickerKind: "files" as const,
  };
  await photoImportStorage("vault-late", "session").replace(checkpoint);
  const channel: PhotoImportTransport = silentTransport();
  const view = render(PhotoImportDrawer, drawerProps(channel, ""));
  expect(screen.getByRole("button", { name: "Choose files" }).hasAttribute("disabled")).toBe(true);
  expect(screen.getByRole("status").textContent).toBe("Waiting for vault identity…");
  await view.rerender({ vaultID: "vault-late" });
  const filePicker = vi.spyOn(
    screen.getByLabelText<HTMLInputElement>("Choose photo files"),
    "click",
  );
  const folderPicker = vi.spyOn(
    screen.getByLabelText<HTMLInputElement>("Choose photo folder"),
    "click",
  );
  await fireEvent.input(screen.getByLabelText("Destination"), {
    target: { value: "/photos" },
  });
  await fireEvent.click(await screen.findByRole("button", { name: "Choose the same files…" }));
  expect(screen.queryByRole("status")).toBeNull();
  expect(filePicker).toHaveBeenCalledOnce();
  expect(folderPicker).not.toHaveBeenCalled();
  expect(screen.getByLabelText<HTMLInputElement>("Destination").value).toBe("/photos");
  expect(screen.queryByRole("alert")).toBeNull();
});

it.each([
  { reject: false, sessionChanged: false },
  { reject: true, sessionChanged: false },
  { reject: false, sessionChanged: true },
  { reject: true, sessionChanged: true },
])(
  "ignores an obsolete checkpoint load after session change: %o",
  async ({ reject, sessionChanged }) => {
    const module = await import("./photoImportStorage.js");
    const createStorage = module.photoImportStorage;
    const selected = [files()[0]];
    const saved = {
      sourceID: "current-source",
      revision: "current",
      destination: "/photos",
      manifestVersion: 2,
      manifestHash: module.photoImportManifest(selected).digest,
      pickerKind: "files" as const,
    };
    await createStorage("current", "session").replace(saved);
    let finish!: (value: typeof saved) => void;
    let fail!: (cause: Error) => void;
    vi.spyOn(module, "photoImportStorage").mockImplementation((id, session) => ({
      ...createStorage(id, "session"),
      load:
        id === "obsolete" || session === "obsolete"
          ? () =>
              new Promise((resolve, reject) => {
                finish = resolve;
                fail = reject;
              })
          : createStorage(id, "session").load,
    }));
    const channel: PhotoImportTransport = transport({ import_id: "new" });
    const view = render(PhotoImportDrawer, {
      channel,
      vaultID: sessionChanged ? "current" : "obsolete",
      session: sessionChanged ? "obsolete" : "session",
      onclose: vi.fn(),
      oncomplete: vi.fn(),
      onauthfailure: vi.fn(),
    });
    await waitFor(() => expect(finish).toBeDefined());
    expect(screen.getByRole("status").textContent).toBe("Loading saved import…");
    await view.rerender({ vaultID: "current", session: "session" });
    await screen.findByRole("button", { name: "Choose the same files…" });
    if (reject) fail(new Error("Obsolete load failed"));
    else finish({ ...saved, sourceID: "obsolete-source", destination: "/obsolete" });
    await tick();
    expect(screen.queryByRole("status")).toBeNull();
    expect(screen.queryByRole("alert")).toBeNull();
    await fireEvent.click(screen.getByRole("button", { name: "Choose the same files…" }));
    expect(screen.getByLabelText<HTMLInputElement>("Destination").value).toBe("/photos");
    await chooseFiles(selected);
    await screen.findByRole("button", { name: "Add 1 remaining group" });
    expect(channel.planPhotoImport).toHaveBeenCalledWith(
      selected,
      "/photos",
      "current-source",
      expect.any(AbortSignal),
      expect.any(Function),
      undefined,
      true,
      true,
    );
  },
);

it.each([false, true])(
  "keeps saved progress after a rejected plan, prior selection: %s",
  async (prior) => {
    const { photoImportStorage, photoImportManifest } = await import("./photoImportStorage.js");
    const storage = photoImportStorage("rejected-plan", "session");
    const saved = {
      sourceID: "selection-a",
      revision: "saved",
      destination: "/old",
      manifestVersion: 2,
      manifestHash: photoImportManifest([files()[0]]).digest,
      pickerKind: "files" as const,
    };
    if (prior) await storage.replace(saved);
    const channel: PhotoImportTransport = {
      planPhotoImport: vi.fn().mockRejectedValue(new APIError("not a directory", 422, "not_dir")),
      uploadPhotoGroup: vi.fn(),
    };
    const props = drawerProps(channel, "rejected-plan");
    const view = render(PhotoImportDrawer, props);
    const chooseName = prior ? "Choose the same files…" : "Choose files";
    await enabled(chooseName);
    if (prior) await fireEvent.click(screen.getByRole("button", { name: chooseName }));
    await chooseFiles([files()[0]]);
    await screen.findByText("not a directory");
    await view.unmount();
    render(PhotoImportDrawer, props);
    await enabled(chooseName);
    expect(await storage.load()).toEqual(prior ? saved : undefined);
    expect(screen.queryByRole("button", { name: "Choose the same files…" }) !== null).toBe(prior);
  },
);

it.each(["cancel", "confirm", "stale"])(
  "preserves unfinished imports during replacement: %s",
  async (action) => {
    const { photoImportStorage } = await import("./photoImportStorage.js");
    const storage = photoImportStorage("replace-vault", "session");
    const channel: PhotoImportTransport = transport({ import_id: "replacement" });
    render(PhotoImportDrawer, drawerProps(channel, "replace-vault"));
    await enabled();
    await chooseFiles([files()[0]]);
    await screen.findByRole("button", { name: "Add 1 group" });
    const checkpoint = (await storage.load())!;
    const selected = [files()[1]];
    await chooseFiles(selected);
    const dialog = await screen.findByRole("dialog", { name: "Replace the unfinished import?" });
    expect(dialog.textContent).toContain(
      "The current selection and its progress will be discarded.",
    );
    expect(channel.planPhotoImport).toHaveBeenCalledOnce();
    if (action === "stale")
      await storage.replace({ ...checkpoint, revision: "other-tab" }, checkpoint);
    await fireEvent.click(
      screen.getByRole("button", { name: action === "cancel" ? "Cancel" : "Replace import" }),
    );
    if (action === "confirm") {
      await waitFor(() => expect(channel.planPhotoImport).toHaveBeenCalledTimes(2));
      await screen.findByRole("button", { name: "Add 1 group" });
      const replacement = await storage.load();
      expect(replacement?.sourceID).not.toBe(checkpoint.sourceID);
      expect(channel.planPhotoImport).toHaveBeenLastCalledWith(
        selected,
        "/",
        replacement?.sourceID,
        expect.any(AbortSignal),
        expect.any(Function),
      );
    } else if (action === "stale") {
      await screen.findByText(
        "Import progress changed in another tab. Close and reopen Add photos.",
      );
      expect((await storage.load())?.revision).toBe("other-tab");
      expect(channel.planPhotoImport).toHaveBeenCalledTimes(2);
    } else {
      expect(await storage.load()).toEqual(checkpoint);
      expect(channel.planPhotoImport).toHaveBeenCalledOnce();
    }
  },
);

it("replans a selection interrupted during its first plan without sending it", async () => {
  const original: PhotoImportTransport = {
    planPhotoImport: vi.fn().mockRejectedValue(new UploadChannelError("Disconnected")),
    uploadPhotoGroup: vi.fn(),
  };
  const replacement: PhotoImportTransport = transport({ import_id: "second" }, added());
  const view = render(PhotoImportDrawer, drawerProps(original, "initial-disconnect"));
  await enabled();
  await chooseFiles([files()[0]]);
  await screen.findByText("Disconnected");
  await view.rerender({ channel: replacement });
  await screen.findByRole("button", { name: "Add 1 group" });
  expect(replacement.uploadPhotoGroup).not.toHaveBeenCalled();
  await fireEvent.click(screen.getByRole("button", { name: "Add 1 group" }));
  await waitFor(() => expect(replacement.uploadPhotoGroup).toHaveBeenCalledOnce());
});

it("replans on a replacement channel and skips an unconfirmed group the vault holds", async () => {
  const original: PhotoImportTransport = {
    planPhotoImport: vi.fn(async (files: File[]) => ({
      import_id: "first",
      groups: [[0], [1]],
      unsupported: [],
      hashes: new Map([
        [files[1], "41e5787e9f28562d07b891b1816b492309d646c0f2829743fa4963a9f9cc1d61"],
      ]),
    })),
    uploadPhotoGroup: vi.fn(async (_id, _group, _files, _signal, progress) => {
      progress("uploading", { processed: 1, total: 1 });
      throw new UploadChannelError("Disconnected");
    }),
  };
  const replacement: PhotoImportTransport = {
    planPhotoImport: vi
      .fn()
      .mockRejectedValueOnce(new Error("Planning failed"))
      .mockResolvedValue({
        import_id: "second",
        groups: [[0], [1]],
        present: [0],
        unsupported: [],
      }),
    uploadPhotoGroup: vi.fn().mockResolvedValue({ status: "added", asset_id: "photo" }),
  };
  const view = render(PhotoImportDrawer, drawerProps(original, "reconnect"));
  await enabled();
  await chooseFiles(files().slice(0, 2));
  await fireEvent.click(await screen.findByRole("button", { name: "Add 2 groups" }));
  await screen.findByText("Unconfirmed: 1");
  await view.rerender({ channel: replacement });
  expect(replacement.planPhotoImport).not.toHaveBeenCalled();
  await screen.findByText("Unconfirmed: 1");
  expect(replacement.uploadPhotoGroup).not.toHaveBeenCalled();
  await fireEvent.click(await screen.findByRole("button", { name: "Add 2 groups" }));
  await screen.findByText("Planning failed");
  expect(replacement.uploadPhotoGroup).not.toHaveBeenCalled();
  await fireEvent.click(screen.getByRole("button", { name: "Add 2 groups" }));
  await waitFor(() => expect(replacement.uploadPhotoGroup).toHaveBeenCalledOnce());
  await screen.findByText("Already in vault: 1");
  expect(replacement.planPhotoImport).toHaveBeenLastCalledWith(
    expect.any(Array),
    "/",
    expect.any(String),
    expect.any(AbortSignal),
    expect.any(Function),
    expect.any(Map),
    true,
    true,
  );
  expect(replacement.uploadPhotoGroup).toHaveBeenCalledWith(
    "second",
    1,
    expect.anything(),
    expect.anything(),
    expect.anything(),
    ["41e5787e9f28562d07b891b1816b492309d646c0f2829743fa4963a9f9cc1d61"],
  );
});

it("retains a selection when the channel changes during checkpoint save", async () => {
  const module = await import("./photoImportStorage.js");
  const actual = await vi.importActual<typeof module>("./photoImportStorage.js");
  vi.spyOn(module, "photoImportStorage").mockImplementation(actual.photoImportStorage);
  let saved: import("./photoImportStorage.js").PhotoImportCheckpoint | undefined;
  let releaseSave!: () => void;
  let saveStarted!: () => void;
  const started = new Promise<void>((resolve) => (saveStarted = resolve));
  const release = new Promise<void>((resolve) => (releaseSave = resolve));
  vi.stubGlobal(
    "fetch",
    vi.fn(async (url: string, options: RequestInit) => {
      if (url.endsWith("/header")) return Response.json({ ready: true, checkpoint: saved });
      if (options.method === "PUT") {
        const body = JSON.parse(options.body as string);
        if (body.expected?.revision !== saved?.revision)
          return Response.json(
            { message: "Conflict", code: "checkpoint_changed" },
            { status: 409 },
          );
        saved = body.next ?? undefined;
        if (saved) {
          saveStarted();
          await release;
        }
        return new Response(null, { status: 204 });
      }
      return Response.json({ checkpoint: saved });
    }),
  );
  const original: PhotoImportTransport = transport({ import_id: "first" });
  const replacement: PhotoImportTransport = transport({ import_id: "second" }, added());
  const view = render(PhotoImportDrawer, drawerProps(original, "save-race"));
  await enabled();
  await chooseFiles([files()[0]]);
  await started;
  const sourceID = saved?.sourceID;
  await view.rerender({ channel: replacement });
  releaseSave();
  await fireEvent.click(await screen.findByRole("button", { name: "Add 1 group" }));
  await waitFor(() => expect(replacement.uploadPhotoGroup).toHaveBeenCalledOnce());
  expect(vi.mocked(replacement.planPhotoImport).mock.calls[0]?.[2]).toBe(sourceID);
  expect(screen.queryByText(/changed in another tab/)).toBeNull();
});

function tripFolder(folder = "Trip") {
  const selected = files();
  for (const file of selected)
    Object.defineProperty(file, "webkitRelativePath", { value: `${folder}/${file.name}` });
  return selected;
}

const recorded = {
  source_id: "1f0c7a52-3a7e-4f55-9a43-5c6f0e2b8d11",
  folder: "Trip",
  groups: 1,
  folder_selection: true,
};

it("finishes a recorded folder import after a lost session by sending only the missing group", async () => {
  browserImports.mockResolvedValue(recorded);
  const adoptedSourceID = "20000000-0000-4000-8000-000000000011";
  const selected = tripFolder("Card");
  const channel: PhotoImportTransport = transport(
    {
      import_id: "recovered",
      source_id: adoptedSourceID,
      groups: [[0, 1], [2]],
      present: [0],
      unsupported: [3],
      skip_reasons: { 3: "Unsupported type" },
    },
    added(),
  );
  const props = drawerProps(channel, "lost-session");
  render(PhotoImportDrawer, props);
  const section = (await screen.findByRole("heading", { name: "Interrupted import found" }))
    .parentElement!;
  expect(browserImports).toHaveBeenCalledWith(undefined, {
    session: "session",
    signal: expect.any(AbortSignal),
  });
  expect(section.querySelector("p")!.textContent).toMatch(
    /^Folder “Trip” · 1 group already in the vault$/,
  );
  expect(
    within(section).getByText("Choose the original destination for this import."),
  ).toBeTruthy();
  expect(
    within(screen.getByRole("region", { name: "Photo source" })).getByRole("heading", {
      name: "Start a new import",
    }),
  ).toBeTruthy();
  const destination = screen.getByLabelText<HTMLInputElement>("Destination");
  expect(screen.getByRole("button", { name: "Dismiss" })).toBeTruthy();
  expect(destination.value).toBe("");
  expect(screen.getByRole("button", { name: "Choose the same folder…" })).toHaveProperty(
    "disabled",
    true,
  );
  await fireEvent.input(destination, { target: { value: "/photos" } });
  expect(screen.getByRole("button", { name: "Choose the same folder…" })).toHaveProperty(
    "disabled",
    false,
  );
  const folderPicker = vi.spyOn(
    screen.getByLabelText<HTMLInputElement>("Choose photo folder"),
    "click",
  );
  await fireEvent.click(screen.getByRole("button", { name: "Choose the same folder…" }));
  expect(folderPicker).toHaveBeenCalledOnce();
  expect(screen.getByLabelText<HTMLInputElement>("Destination").value).toBe("/photos");
  await chooseFolder(selected);
  const add = await screen.findByRole("button", { name: "Add 1 remaining group" });
  expect(destination.value).toBe("/photos");
  expect(destination.disabled).toBe(true);
  expect(section.querySelector("p")!.textContent).toBe(
    "Folder “Card” · 1 of 2 groups already in the vault",
  );
  expect(screen.queryByText("Already in the vault")).toBeNull();
  const rows = screen.getAllByRole("listitem");
  expect(rows).toHaveLength(2);
  expect(rows[0]!.textContent).toContain("Card/movie.MP4");
  expect(rows[1]!.textContent).toContain("Card/notes.txt");
  expect(rows[1]!.textContent).toContain("Unsupported type");
  expect(screen.getByText("Skipped: 1")).toBeTruthy();
  expect(screen.queryByText(/: 0(?:\D|$)/)).toBeNull();
  expect(within(rows[0]!).queryByText("Ready")).toBeNull();
  expect(screen.queryByText("Keep this tab open until the import finishes.")).toBeNull();
  expect(channel.planPhotoImport).toHaveBeenCalledWith(
    selected,
    "/photos",
    recorded.source_id,
    expect.any(AbortSignal),
    expect.any(Function),
    undefined,
    true,
    false,
  );
  expect(savedImports.get("lost-session")?.sourceID).toBe(adoptedSourceID);
  await fireEvent.click(add);
  await waitFor(() => expect(props.oncomplete).toHaveBeenCalledOnce());
  expect(channel.uploadPhotoGroup).toHaveBeenCalledExactlyOnceWith(
    "recovered",
    1,
    [selected[2]],
    expect.any(AbortSignal),
    expect.any(Function),
    [""],
  );
  expect(screen.getByText("Already in vault: 1")).toBeTruthy();
  expect(screen.getByText("Added: 1")).toBeTruthy();
  const completedRows = screen.getAllByRole("listitem");
  expect(completedRows).toHaveLength(3);
  expect(completedRows[0]!.textContent).toContain("Card/capture.ARW");
  expect(completedRows[0]!.textContent).toContain("Card/capture.JPG");
  expect(completedRows[0]!.textContent).toContain("Already in vault");
  expect(completedRows[1]!.textContent).toContain("Card/movie.MP4");
  expect(completedRows[1]!.textContent).toContain("Added");
  expect(completedRows[2]!.textContent).toContain("Unsupported type");
  expect(screen.getByLabelText<HTMLInputElement>("Destination").value).toBe("/photos");
  expect(screen.queryByText("Keep this tab open until the import finishes.")).toBeNull();
  expect(screen.queryByText(/^(Failed|Ambiguous|Unconfirmed)/)).toBeNull();
  expect(screen.getByText("Skipped: 1")).toBeTruthy();
  expect(screen.queryByRole("heading", { name: "Interrupted import found" })).toBeNull();
  expect(savedImports.has("lost-session")).toBe(false);
  const { settledPhotoImports } = await import("./photoImportStorage.js");
  expect(settledPhotoImports("lost-session").get()).toBe(adoptedSourceID);
});

it("starts a new import from the regular picker while an interrupted import is offered", async () => {
  browserImports.mockResolvedValue(recorded);
  const selected = files().slice(0, 2);
  const channel: PhotoImportTransport = transport({ import_id: "fresh", groups: [[0], [1]] });
  render(PhotoImportDrawer, drawerProps(channel, "fresh-during-recovery"));
  await screen.findByRole("heading", { name: "Interrupted import found" });
  await fireEvent.input(screen.getByLabelText("Destination"), {
    target: { value: "/photos" },
  });
  await fireEvent.click(screen.getByRole("button", { name: "Choose files" }));
  await chooseFiles(selected);
  await screen.findByRole("button", { name: "Add 2 groups" });
  expect(channel.planPhotoImport).toHaveBeenCalledExactlyOnceWith(
    selected,
    "/photos",
    expect.any(String),
    expect.any(AbortSignal),
    expect.any(Function),
  );
  const sourceID = vi.mocked(channel.planPhotoImport).mock.calls[0][2];
  expect(sourceID).not.toBe(recorded.source_id);
  expect(savedImports.get("fresh-during-recovery")?.sourceID).toBe(sourceID);
  expect(screen.queryByRole("heading", { name: "Interrupted import found" })).toBeNull();
  expect(screen.queryByRole("button", { name: /remaining/ })).toBeNull();
  const destination = screen.getByLabelText<HTMLInputElement>("Destination");
  expect(destination.value).toBe("/photos");
});

it("settles a recovered import whose groups are all in the vault and hides it on reopening", async () => {
  browserImports.mockResolvedValue({ ...recorded, groups: 2 });
  const channel: PhotoImportTransport = transport({
    import_id: "recovered",
    groups: [[0, 1], [2]],
    present: [0, 1],
    unsupported: [3],
    skip_reasons: { 3: "Unsupported type" },
  });
  const props = drawerProps(channel, "all-present");
  const view = render(PhotoImportDrawer, props);
  await screen.findByRole("heading", { name: "Interrupted import found" });
  await fireEvent.input(screen.getByLabelText("Destination"), {
    target: { value: "/photos" },
  });
  await fireEvent.click(screen.getByRole("button", { name: "Choose the same folder…" }));
  await chooseFolder(tripFolder());
  await screen.findByText("Already in vault: 2");
  await waitFor(() =>
    expect(screen.queryByRole("heading", { name: "Interrupted import found" })).toBeNull(),
  );
  expect(screen.queryByRole("button", { name: /^Add / })).toBeNull();
  expect(channel.uploadPhotoGroup).not.toHaveBeenCalled();
  expect(savedImports.has("all-present")).toBe(false);
  view.unmount();
  render(PhotoImportDrawer, props);
  await enabled("Choose folder");
  expect(screen.queryByRole("heading", { name: "Interrupted import found" })).toBeNull();
});

it.each([true, false])("dismisses an interrupted import with checkpoint=%s", async (checkpoint) => {
  if (checkpoint)
    savedImports.set("dismiss", {
      sourceID: recorded.source_id,
      revision: "saved",
      destination: "/photos",
      manifestVersion: 2,
      manifestHash: "a".repeat(64),
      pickerKind: "folder",
    });
  browserImports.mockResolvedValue(recorded);
  render(PhotoImportDrawer, drawerProps(silentTransport(), "dismiss"));
  await screen.findByRole("heading", { name: "Interrupted import found" });
  await fireEvent.click(screen.getByRole("button", { name: "Dismiss" }));
  await waitFor(() =>
    expect(screen.queryByRole("heading", { name: "Interrupted import found" })).toBeNull(),
  );
  expect(savedImports.has("dismiss")).toBe(false);
  expect(browserImports).toHaveBeenCalledTimes(1);
  expect(screen.getByRole("button", { name: "Choose folder" })).toBeTruthy();
});

it.each([
  ["null", "files"],
  ["rejected", "folder"],
] as const)("shows saved import progress after a %s summary lookup", async (lookup, pickerKind) => {
  const { photoImportManifest } = await import("./photoImportStorage.js");
  const selected = pickerKind === "files" ? [files()[0]] : tripFolder();
  savedImports.set("saved-summary", {
    sourceID: "saved-source",
    revision: "saved",
    destination: "/photos",
    manifestVersion: 2,
    manifestHash: photoImportManifest(selected).digest,
    pickerKind,
  });
  if (lookup === "rejected")
    browserImports.mockRejectedValueOnce(new APIError("Daemon unavailable", 503, "unavailable"));
  else browserImports.mockResolvedValueOnce(null);
  const channel: PhotoImportTransport = {
    planPhotoImport: vi
      .fn()
      .mockRejectedValue(new APIError("Stop after planning", 500, "internal")),
    uploadPhotoGroup: vi.fn(),
  };
  render(PhotoImportDrawer, drawerProps(channel, "saved-summary"));
  const section = (await screen.findByRole("heading", { name: "Interrupted import found" }))
    .parentElement!;
  expect(browserImports).toHaveBeenCalledWith(
    { source_id: "saved-source" },
    { session: "session", signal: expect.any(AbortSignal) },
  );
  expect(section.querySelector("p")!.textContent).toBe(
    pickerKind === "files" ? "Import of chosen files" : "Import from a folder",
  );
  expect(screen.getByLabelText<HTMLInputElement>("Destination").value).toBe("/photos");
  expect(
    screen.getByRole("button", {
      name: pickerKind === "files" ? "Choose the same files…" : "Choose the same folder…",
    }),
  ).toHaveProperty("disabled", false);
  expect(screen.queryByText(/Could not check the vault/)).toBeNull();
  if (lookup === "rejected") {
    expect(screen.queryByRole("button", { name: "Check again" })).toBeNull();
    await fireEvent.click(screen.getByRole("button", { name: "Choose the same folder…" }));
    await chooseFolder(selected);
    await screen.findByText("Stop after planning");
    expect(vi.mocked(channel.planPhotoImport).mock.calls[0]?.slice(0, 3)).toEqual([
      selected,
      "/photos",
      "saved-source",
    ]);
  }
});

it("keeps a checkpointed import offered when a selected file has changed", async () => {
  const selected = tripFolder();
  const { photoImportManifest } = await import("./photoImportStorage.js");
  savedImports.set("changed-checkpoint", {
    sourceID: recorded.source_id,
    revision: "saved",
    destination: "/photos",
    manifestVersion: 2,
    manifestHash: photoImportManifest(selected).digest,
    pickerKind: "folder",
  });
  browserImports.mockResolvedValue(recorded);
  const channel: PhotoImportTransport = {
    planPhotoImport: vi
      .fn()
      .mockRejectedValue(
        new APIError(
          "A selected file has different bytes from this import. Start a new import to save it.",
          409,
          "photo_import_changed",
        ),
      ),
    uploadPhotoGroup: vi.fn(),
  };
  render(PhotoImportDrawer, drawerProps(channel, "changed-checkpoint"));
  await screen.findByRole("heading", { name: "Interrupted import found" });
  await fireEvent.click(screen.getByRole("button", { name: "Choose the same folder…" }));
  await chooseFolder(selected);
  await screen.findByText(/A selected file has different bytes from this import/);
  expect(screen.getByRole("button", { name: "Choose the same folder…" })).toHaveProperty(
    "disabled",
    false,
  );
  expect(channel.uploadPhotoGroup).not.toHaveBeenCalled();
  expect(savedImports.get("changed-checkpoint")?.sourceID).toBe(recorded.source_id);
  expect(vi.mocked(channel.planPhotoImport).mock.calls[0]?.slice(1, 3)).toEqual([
    "/photos",
    recorded.source_id,
  ]);
});

it("keeps a fresh import closed until a failed recovery lookup succeeds", async () => {
  browserImports.mockRejectedValueOnce(new APIError("Daemon unavailable", 503, "unavailable"));
  browserImports.mockResolvedValueOnce(recorded);
  const channel: PhotoImportTransport = silentTransport();
  render(PhotoImportDrawer, drawerProps(channel, "lookup-failed"));
  await screen.findByText(
    "Could not check the vault for an interrupted import. Daemon unavailable",
  );
  for (const name of ["Choose files", "Choose folder"])
    expect(screen.getByRole("button", { name })).toHaveProperty("disabled", true);
  expect(screen.getByLabelText<HTMLInputElement>("Destination").disabled).toBe(true);
  await chooseFiles(files().slice(0, 1));
  expect(channel.planPhotoImport).not.toHaveBeenCalled();
  expect(savedImports.has("lookup-failed")).toBe(false);
  await fireEvent.click(screen.getByRole("button", { name: "Check again" }));
  await screen.findByRole("heading", { name: "Interrupted import found" });
  expect(browserImports).toHaveBeenCalledTimes(2);
  expect(browserImports).toHaveBeenLastCalledWith(undefined, {
    session: "session",
    signal: expect.any(AbortSignal),
  });
  expect(screen.queryByText(/Could not check the vault/)).toBeNull();
});

it("resumes a saved checkpoint under its own ID when its summary lookup fails", async () => {
  const { photoImportManifest } = await import("./photoImportStorage.js");
  const selected = tripFolder();
  savedImports.set("summary-failed", {
    sourceID: "saved-source",
    revision: "saved",
    destination: "/photos",
    manifestVersion: 2,
    manifestHash: photoImportManifest(selected).digest,
    pickerKind: "folder",
  });
  browserImports.mockRejectedValue(new APIError("Daemon unavailable", 503, "unavailable"));
  const channel: PhotoImportTransport = {
    planPhotoImport: vi
      .fn()
      .mockRejectedValue(new APIError("Stop after planning", 500, "internal")),
    uploadPhotoGroup: vi.fn(),
  };
  render(PhotoImportDrawer, drawerProps(channel, "summary-failed"));
  const section = (await screen.findByRole("heading", { name: "Interrupted import found" }))
    .parentElement!;
  expect(browserImports).toHaveBeenCalledWith(
    { source_id: "saved-source" },
    { session: "session", signal: expect.any(AbortSignal) },
  );
  expect(section.querySelector("p")!.textContent).toBe("Import from a folder");
  expect(screen.queryByText(/Could not check the vault/)).toBeNull();
  expect(screen.queryByRole("button", { name: "Check again" })).toBeNull();
  expect(screen.getByLabelText<HTMLInputElement>("Destination").value).toBe("/photos");
  await fireEvent.click(screen.getByRole("button", { name: "Choose the same folder…" }));
  await chooseFolder(selected);
  await screen.findByText("Stop after planning");
  expect(vi.mocked(channel.planPhotoImport).mock.calls[0]?.slice(0, 3)).toEqual([
    selected,
    "/photos",
    "saved-source",
  ]);
});

// Node's Web Locks, shared by drawers standing in for two tabs.
function useLocks(query = () => locks.query()) {
  // Node rejects jsdom's AbortSignal, so requests are passed on without one. A lock another tab
  // waited for stays held until that tab's release arrives, one turn later here.
  const request = (
    name: string,
    { ifAvailable }: { ifAvailable?: boolean },
    callback: (lock: unknown) => unknown,
  ) =>
    locks.request(name, { ifAvailable }, async (lock) => {
      await callback(lock);
      if (!ifAvailable) await new Promise((resolve) => setTimeout(resolve));
    });
  Object.defineProperty(navigator, "locks", { configurable: true, value: { request, query } });
}

it.each(["opened during it", "dismisses", "replaces"] as const)(
  "leaves a running import alone in a second tab that %s",
  async (second) => {
    useLocks();
    try {
      let finish!: (receipt: PhotoGroupReceipt) => void;
      const upload = vi.fn(() => new Promise<PhotoGroupReceipt>((resolve) => (finish = resolve)));
      const first = render(
        PhotoImportDrawer,
        drawerProps(transport({ import_id: "running" }, upload), "two-tabs"),
      );
      const a = within(first.baseElement.appendChild(first.container));
      await enabled();
      await chooseFiles([files()[0]]);
      const add = await a.findByRole("button", { name: "Add 1 group" });
      const channel = silentTransport();
      const openSecond = () => {
        const view = render(PhotoImportDrawer, drawerProps(channel, "two-tabs"));
        return within(view.container);
      };
      // The other two tabs opened before Add was clicked, so they still offer the saved import.
      let b = second === "opened during it" ? undefined : openSecond();
      await b?.findByRole("button", { name: "Dismiss" });
      await fireEvent.click(add);
      await waitFor(() => expect(upload).toHaveBeenCalledOnce());
      const saved = savedImports.get("two-tabs");
      b ??= openSecond();
      if (second === "dismisses") await fireEvent.click(b.getByRole("button", { name: "Dismiss" }));
      if (second === "replaces") {
        await fireEvent.change(b.getByLabelText("Choose photo files"), {
          target: { files: [files()[2]] },
        });
      }
      await b.findByText("An import is running in another tab.");
      expect(screen.queryByRole("button", { name: "Replace import" })).toBeNull();
      expect(b.queryByRole("button", { name: /Dismiss|Choose|^Add / })).toBeNull();
      expect(savedImports.get("two-tabs")).toBe(saved);
      expect(channel.planPhotoImport).not.toHaveBeenCalled();

      finish({ status: "added", asset_id: "photo-1" });
      await a.findByText("Added: 1");
    } finally {
      Reflect.deleteProperty(navigator, "locks");
    }
  },
);

it.each(["dismisses a resume still hashing", "replaces before Add is clicked"] as const)(
  "holds off a second tab while one tab is planning: it %s",
  async (race) => {
    useLocks();
    try {
      let planned!: (plan: Plan) => void;
      const slow = {
        planPhotoImport: vi.fn(() => new Promise<Plan>((resolve) => (planned = resolve))),
        uploadPhotoGroup: vi.fn(),
      };
      const resume = race === "dismisses a resume still hashing";
      if (resume) {
        const { photoImportManifest } = await import("./photoImportStorage.js");
        savedImports.set("planning-tabs", {
          sourceID: "saved-source",
          revision: "saved",
          destination: "/",
          manifestVersion: 2,
          manifestHash: photoImportManifest([files()[0]]).digest,
          pickerKind: "files",
        });
      }
      const fast = transport({ import_id: "planned" });
      const open = (channel: PhotoImportTransport) => {
        const view = render(PhotoImportDrawer, drawerProps(channel, "planning-tabs"));
        return within(view.baseElement.appendChild(view.container));
      };
      const choose = (tab: ReturnType<typeof open>, file: File) =>
        fireEvent.change(tab.getByLabelText("Choose photo files"), { target: { files: [file] } });
      const ready = (tab: ReturnType<typeof open>) =>
        waitFor(() =>
          expect(tab.getByRole("button", { name: "Choose files" })).toHaveProperty(
            "disabled",
            false,
          ),
        );
      // Tab a plans slowly when it resumes; otherwise it has planned before tab b starts to.
      const a = open(resume ? slow : fast);
      await ready(a);
      if (!resume) {
        await choose(a, files()[0]);
        await a.findByRole("button", { name: "Add 1 group" });
      }
      const b = open(resume ? fast : slow);
      await ready(b);
      if (resume) {
        await fireEvent.click(a.getByRole("button", { name: "Choose the same files…" }));
        await choose(a, files()[0]);
        await waitFor(() => expect(slow.planPhotoImport).toHaveBeenCalledOnce());
        const saved = savedImports.get("planning-tabs");
        await fireEvent.click(b.getByRole("button", { name: "Dismiss" }));
        await b.findByText("An import is running in another tab.");
        expect(savedImports.get("planning-tabs")).toBe(saved);
        planned({ import_id: "resumed", groups: [[0]], unsupported: [] });
        await a.findByRole("button", { name: "Add 1 remaining group" });
      } else {
        await choose(b, files()[2]);
        await fireEvent.click(await screen.findByRole("button", { name: "Replace import" }));
        await waitFor(() => expect(slow.planPhotoImport).toHaveBeenCalledOnce());
        await fireEvent.click(a.getByRole("button", { name: "Add 1 group" }));
        await a.findByText("An import is running in another tab.");
        expect(fast.uploadPhotoGroup).not.toHaveBeenCalled();
        planned({ import_id: "replacement", groups: [[0]], unsupported: [] });
        await b.findByRole("button", { name: "Add 1 group" });
      }
    } finally {
      Reflect.deleteProperty(navigator, "locks");
    }
  },
);

// A drawer that has planned one group, and whose upload lasts until `finish`.
async function plannedTab(vaultID: string, callbacks = {}) {
  let receive!: (receipt: PhotoGroupReceipt) => void;
  const upload = vi.fn(() => new Promise<PhotoGroupReceipt>((resolve) => (receive = resolve)));
  const channel = transport({ import_id: "running" }, upload);
  const view = render(PhotoImportDrawer, drawerProps(channel, vaultID, callbacks));
  const tab = within(view.container);
  await enabled();
  await chooseFiles([files()[0]]);
  const add = await tab.findByRole("button", { name: "Add 1 group" });
  const finish = () => receive({ status: "added", asset_id: "photo-1" });
  return { view, tab, add, upload, finish };
}

const openTab = (vaultID: string) =>
  within(render(PhotoImportDrawer, drawerProps(silentTransport(), vaultID)).container);

it("does not offer a saved import whose lookup answers after another tab starts it", async () => {
  useLocks();
  try {
    const a = await plannedTab("late-lookup");
    let answer: ((found: null) => void) | undefined;
    browserImports.mockImplementationOnce(() => new Promise((resolve) => (answer = resolve)));
    const b = openTab("late-lookup");
    await waitFor(() => expect(answer).toBeDefined());
    await fireEvent.click(a.add);
    await waitFor(() => expect(a.upload).toHaveBeenCalledOnce());
    answer!(null);
    await b.findByText("An import is running in another tab.");
    expect(b.queryByRole("button", { name: /Dismiss|Choose|^Add / })).toBeNull();
    a.finish();
    await a.tab.findByText("Added: 1");
  } finally {
    Reflect.deleteProperty(navigator, "locks");
  }
});

it("hides Dismiss when the other import ends just after Dismiss is refused", async () => {
  useLocks();
  try {
    const a = await plannedTab("ends-after-refusal");
    const b = openTab("ends-after-refusal");
    const dismiss = await b.findByRole("button", { name: "Dismiss" });
    await fireEvent.click(a.add);
    await waitFor(() => expect(a.upload).toHaveBeenCalledOnce());
    // The import ends before anything can ask who holds the lock.
    useLocks(async () => {
      a.finish();
      await locks.request("docbank-photo-import:ends-after-refusal", () => {});
      return locks.query();
    });
    await fireEvent.click(dismiss);
    await b.findByText("An import is running in another tab.");
    expect(b.queryByRole("button", { name: "Dismiss" })).toBeNull();
    a.finish();
    await a.tab.findByText("Added: 1");
  } finally {
    Reflect.deleteProperty(navigator, "locks");
  }
});

it("tells a watching tab to reopen Add photos once the other import ends", async () => {
  useLocks();
  try {
    const a = await plannedTab("watching");
    await fireEvent.click(a.add);
    await waitFor(() => expect(a.upload).toHaveBeenCalledOnce());
    const b = openTab("watching");
    await b.findByText("An import is running in another tab.");
    a.finish();
    await a.tab.findByText("Added: 1");
    b.getByText("After the import finishes or stops, reopen Add photos.");
  } finally {
    Reflect.deleteProperty(navigator, "locks");
  }
});

it("lets the importing tab add after replanning while a second tab is open", async () => {
  useLocks();
  try {
    const a = await plannedTab("replanning");
    let planned!: (plan: Plan) => void;
    const upload = vi.fn().mockResolvedValue({ status: "added", asset_id: "photo-1" });
    const reconnected: PhotoImportTransport = {
      planPhotoImport: vi.fn(() => new Promise<Plan>((resolve) => (planned = resolve))),
      uploadPhotoGroup: upload,
    };
    await a.view.rerender(drawerProps(reconnected, "replanning"));
    await fireEvent.click(a.add);
    await waitFor(() => expect(reconnected.planPhotoImport).toHaveBeenCalledOnce());
    const b = openTab("replanning");
    await b.findByText("An import is running in another tab.");
    planned({ import_id: "replanned", groups: [[0]], unsupported: [] });
    await waitFor(() => expect(upload).toHaveBeenCalledOnce());
    await a.tab.findByText("Added: 1");
  } finally {
    Reflect.deleteProperty(navigator, "locks");
  }
});

it("does not offer a new selection while this tab is still dismissing", async () => {
  useLocks();
  try {
    savedImports.set("slow-dismiss", {
      sourceID: "saved-source",
      revision: "saved",
      destination: "/",
      manifestVersion: 2,
      manifestHash: "saved-hash",
      pickerKind: "files",
    });
    const module = await import("./photoImportStorage.js");
    const createStorage = module.photoImportStorage;
    let remove: (() => void) | undefined;
    vi.spyOn(module, "photoImportStorage").mockImplementation((id, session) => {
      const storage = createStorage(id, session);
      return {
        ...storage,
        async replace(next, expected) {
          await new Promise<void>((resolve) => (remove = resolve));
          return storage.replace(next, expected);
        },
      };
    });
    render(PhotoImportDrawer, drawerProps(silentTransport(), "slow-dismiss"));
    await enabled();
    await fireEvent.click(await screen.findByRole("button", { name: "Dismiss" }));
    await waitFor(() => expect(remove).toBeDefined());
    for (const name of ["Choose files", "Choose folder", "Choose the same files…"])
      expect(screen.getByRole("button", { name })).toHaveProperty("disabled", true);
    await chooseFiles([files()[0]]);
    await new Promise((resolve) => setTimeout(resolve));
    expect(screen.queryByText("An import is running in another tab.")).toBeNull();
    remove!();
    await enabled();
    expect(savedImports.has("slow-dismiss")).toBe(false);
  } finally {
    Reflect.deleteProperty(navigator, "locks");
  }
});

it("imports for the session when the browser refuses Web Locks", async () => {
  const refuse = () => Promise.reject(new DOMException("Access is denied", "SecurityError"));
  Object.defineProperty(navigator, "locks", {
    configurable: true,
    value: { request: refuse, query: refuse },
  });
  try {
    const a = await plannedTab("refused-locks");
    await fireEvent.click(a.add);
    await waitFor(() => expect(a.upload).toHaveBeenCalledOnce());
    a.finish();
    await a.tab.findByText("Added: 1");
  } finally {
    Reflect.deleteProperty(navigator, "locks");
  }
});

it("lets another tab import while the library refreshes after the last upload", async () => {
  useLocks();
  try {
    let refreshed!: () => void;
    const complete = vi.fn(() => new Promise<void>((resolve) => (refreshed = resolve)));
    const a = await plannedTab("refreshing", { oncomplete: complete });
    await fireEvent.click(a.add);
    await waitFor(() => expect(a.upload).toHaveBeenCalledOnce());
    a.finish();
    await waitFor(() => expect(complete).toHaveBeenCalledOnce());
    const b = openTab("refreshing");
    await waitFor(() =>
      expect(b.getByRole("button", { name: "Choose files" })).toHaveProperty("disabled", false),
    );
    expect(a.tab.getByRole("button", { name: "Choose files" })).toHaveProperty("disabled", true);
    refreshed();
  } finally {
    Reflect.deleteProperty(navigator, "locks");
  }
});

it("frees the lock and saves nothing when closed while planning", async () => {
  useLocks();
  try {
    let planned!: (plan: Plan) => void;
    const slow = {
      planPhotoImport: vi.fn(() => new Promise<Plan>((resolve) => (planned = resolve))),
      uploadPhotoGroup: vi.fn(),
    };
    const view = render(PhotoImportDrawer, drawerProps(slow, "closed-planning"));
    await enabled();
    await chooseFiles([files()[0]]);
    await waitFor(() => expect(slow.planPhotoImport).toHaveBeenCalledOnce());
    view.unmount();
    // A release takes effect a turn later.
    await new Promise((resolve) => setTimeout(resolve));
    openTab("closed-planning");
    await enabled();
    planned({ import_id: "late", groups: [[0]], unsupported: [] });
    await new Promise((resolve) => setTimeout(resolve));
    expect(savedImports.has("closed-planning")).toBe(false);
  } finally {
    Reflect.deleteProperty(navigator, "locks");
  }
});

it("keeps a typed destination when Escape closes the drawer, until the import starts", async () => {
  const open = () => {
    const view = render(
      PhotoImportDrawer,
      drawerProps(transport({ import_id: "import-1" }, added()), "vault-draft", {
        onclose: () => view.unmount(),
      }),
    );
    return screen.getByLabelText<HTMLInputElement>("Destination");
  };
  const first = open();
  await enabled();
  await fireEvent.input(first, { target: { value: "/trips/harbor" } });
  await fireEvent.keyDown(document.body, { key: "Escape" });
  await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());

  expect(open().value).toBe("/trips/harbor");
  await enabled();
  await chooseFiles([files()[0]]);
  await fireEvent.click(await screen.findByRole("button", { name: "Add 1 group" }));
  await screen.findByText("Added: 1");
  await fireEvent.keyDown(document.body, { key: "Escape" });
  await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());

  expect(open().value).toBe("/");
});

it("restores a typed destination when the vault identity arrives late", async () => {
  const first = render(PhotoImportDrawer, drawerProps(silentTransport(), "vault-late-draft"));
  await enabled();
  await fireEvent.input(screen.getByLabelText("Destination"), { target: { value: "/trips" } });
  first.unmount();
  const view = render(PhotoImportDrawer, drawerProps(silentTransport(), ""));
  await view.rerender({ vaultID: "vault-late-draft" });
  await enabled();
  expect(screen.getByLabelText("Destination")).toHaveProperty("value", "/trips");
});

it("does not reuse a resumed import's destination for the next import", async () => {
  const props = drawerProps(transport({ import_id: "import-1" }, added()), "vault-resumed-draft");
  render(PhotoImportDrawer, props);
  await enabled();
  await fireEvent.input(screen.getByLabelText("Destination"), { target: { value: "/trips" } });
  await chooseFiles([files()[0]]);
  await screen.findByRole("button", { name: "Add 1 group" });
  cleanup();

  render(PhotoImportDrawer, props);
  await fireEvent.click(await screen.findByRole("button", { name: "Choose the same files…" }));
  expect(screen.getByLabelText("Destination")).toHaveProperty("value", "/trips");
  await chooseFiles([files()[0]]);
  await fireEvent.click(await screen.findByRole("button", { name: /^Add 1/ }));
  await screen.findByText("Added: 1");
  cleanup();

  render(PhotoImportDrawer, props);
  await enabled();
  expect(screen.getByLabelText("Destination")).toHaveProperty("value", "/");
});

it("clears a used destination when this browser cannot save progress", async () => {
  const module = await import("./photoImportStorage.js");
  const blocked = Promise.reject(new APIError("blocked", 500, "checkpoint_storage"));
  blocked.catch(() => {});
  vi.spyOn(module, "photoImportStorage").mockReturnValue({
    saved: () => blocked,
    load: () => blocked,
    replace: () => blocked,
  });
  const props = drawerProps(transport({ import_id: "import-1" }, added()), "vault-session-only");
  render(PhotoImportDrawer, props);
  await enabled();
  await screen.findByText("Import progress is not saved in this browser.");
  await fireEvent.input(screen.getByLabelText("Destination"), { target: { value: "/trips" } });
  await chooseFiles([files()[0]]);
  await screen.findByRole("button", { name: "Add 1 group" });
  cleanup();

  render(PhotoImportDrawer, props);
  await enabled();
  expect(screen.getByLabelText("Destination")).toHaveProperty("value", "/trips");
  await chooseFiles([files()[0]]);
  await screen.findByRole("button", { name: "Add 1 group" });
  // Choosing other files plans the import again.
  await chooseFiles([files()[1]]);
  await fireEvent.click(await screen.findByRole("button", { name: "Replace import" }));
  await waitFor(() => expect(props.channel.planPhotoImport).toHaveBeenCalledTimes(3));
  await fireEvent.click(await screen.findByRole("button", { name: "Add 1 group" }));
  await screen.findByText("Added: 1");
  cleanup();

  render(PhotoImportDrawer, props);
  await enabled();
  expect(screen.getByLabelText("Destination")).toHaveProperty("value", "/");
});
