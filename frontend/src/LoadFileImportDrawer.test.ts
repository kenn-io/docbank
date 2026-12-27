import { afterEach, expect, it, vi } from "vite-plus/test";
import { cleanup, fireEvent, render, screen } from "@testing-library/svelte";
import * as loadfile from "./loadfile.js";
import { APIError } from "./api-transport.js";
import LoadFileImportDrawer from "./LoadFileImportDrawer.svelte";
import { whenTransferEnds } from "./runningTransfer.js";

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  vi.useRealTimers();
  vi.unstubAllGlobals();
  Reflect.deleteProperty(Element.prototype, "scrollIntoView");
});
const props = {
  session: "session",
  channel: { uploadPackageContainer: vi.fn() },
  destination: "/review",
  onclose: vi.fn(),
  oncomplete: vi.fn(),
  onauthfailure: vi.fn(),
};
const preview = {
  preflight_id: "preflight",
  source_kind: "container",
  source_ref: "source",
  profile_sha256: "a".repeat(64),
  mapping_sha256: "b".repeat(64),
  manifest_sha256: "c".repeat(64),
  volumes: [],
  records: 2,
  pages: 3,
  diagnostic_count: 0,
  diagnostics: [],
  blocking: false,
  created_at: "2026-09-21T00:00:00Z",
  expires_at: "2026-09-22T00:00:00Z",
};

it("defers restart until the load-file upload ends", async () => {
  let fail!: (error: Error) => void;
  const upload = vi.spyOn(loadfile, "uploadPackageZIP").mockImplementation(
    () =>
      new Promise<never>((_, reject) => {
        fail = reject;
      }),
  );
  render(LoadFileImportDrawer, props);
  await fireEvent.change(screen.getByLabelText("Choose load-file ZIP"), {
    target: { files: [new File(["zip"], "review.zip")] },
  });
  await fireEvent.click(screen.getByRole("button", { name: "Upload and preview" }));
  expect(upload).toHaveBeenCalledOnce();
  const restart = vi.fn();
  whenTransferEnds(restart);
  expect(restart).not.toHaveBeenCalled();
  fail(new Error("Upload failed"));
  await vi.waitFor(() => expect(restart).toHaveBeenCalledOnce());
});

it("requires review before import and defers restart from preview through completion", async () => {
  vi.spyOn(loadfile, "uploadPackageZIP").mockResolvedValue({
    container_id: "source",
    format: "zip",
    state: "sealed",
    sha256: "d".repeat(64),
    size: 3,
  });
  vi.spyOn(loadfile, "preflightPackageZIP").mockResolvedValue(preview);
  const queued = {
    operation_id: "operation",
    job_id: "job",
    package_id: "package",
    preflight_id: "preflight",
    state: "queued",
    committed: 0,
    total: 2,
    gap_count: 0,
    gaps: [],
    created_at: "now",
    updated_at: "now",
  };
  const start = vi.spyOn(loadfile, "startPackageImport").mockResolvedValue(queued);
  vi.spyOn(loadfile, "readPackageImport")
    .mockResolvedValueOnce({ ...queued, state: "running" })
    .mockResolvedValueOnce({ ...queued, state: "complete", committed: 2 });
  render(LoadFileImportDrawer, props);
  await fireEvent.change(screen.getByLabelText("Choose load-file ZIP"), {
    target: { files: [new File(["zip"], "review.zip")] },
  });
  expect(screen.queryByRole("button", { name: "Import package" })).toBeNull();
  await fireEvent.click(screen.getByRole("button", { name: "Upload and preview" }));
  expect(await screen.findByText("2")).toBeTruthy();
  const restart = vi.fn();
  whenTransferEnds(restart);
  expect(restart).not.toHaveBeenCalled();
  const name = screen.getByLabelText("Package name");
  for (const [value, refused] of [
    ["March delivery", true],
    ["F\u00e9vrier", true],
    ["March-delivery_1.2", false],
  ] as const) {
    await fireEvent.input(name, { target: { value } });
    expect(
      (screen.getByRole("button", { name: "Import package" }) as HTMLButtonElement).disabled,
    ).toBe(refused);
  }
  vi.useFakeTimers();
  await fireEvent.click(screen.getByRole("button", { name: "Import package" }));
  expect(start).toHaveBeenCalledWith(
    "session",
    expect.objectContaining({
      into: "/review",
      preflight_id: "preflight",
      index_supplied_text: true,
    }),
    expect.any(AbortSignal),
  );
  await vi.advanceTimersByTimeAsync(0);
  expect(screen.getByText("Package import")).toBeTruthy();
  expect(restart).not.toHaveBeenCalled();
  await vi.advanceTimersByTimeAsync(1000);
  expect(restart).not.toHaveBeenCalled();
  await vi.advanceTimersByTimeAsync(1000);
  expect(restart).toHaveBeenCalledOnce();
});

it("refreshes an expired preview using the sealed upload before retrying import", async () => {
  const upload = vi.spyOn(loadfile, "uploadPackageZIP").mockResolvedValue({
    container_id: "source",
    format: "zip",
    state: "sealed",
    sha256: "d".repeat(64),
    size: 3,
  });
  const preflight = vi
    .spyOn(loadfile, "preflightPackageZIP")
    .mockResolvedValueOnce(preview)
    .mockResolvedValueOnce({ ...preview, preflight_id: "refreshed-preflight", records: 3 });
  const start = vi
    .spyOn(loadfile, "startPackageImport")
    .mockRejectedValueOnce(new APIError("not found", 404, "not_found"))
    .mockResolvedValueOnce({
      operation_id: "operation",
      job_id: "job",
      package_id: "package",
      preflight_id: "refreshed-preflight",
      state: "queued",
      committed: 0,
      total: 3,
      gap_count: 0,
      gaps: [],
      created_at: "now",
      updated_at: "now",
    });
  render(LoadFileImportDrawer, props);
  await fireEvent.change(screen.getByLabelText("Choose load-file ZIP"), {
    target: { files: [new File(["zip"], "review.zip")] },
  });
  await fireEvent.click(screen.getByRole("button", { name: "Upload and preview" }));
  expect(await screen.findByText("Package preview")).toBeTruthy();
  await fireEvent.click(screen.getByRole("button", { name: "Import package" }));
  expect((await screen.findByRole("alert")).textContent).toBe("not found");
  expect(start.mock.calls[0][1].preflight_id).toBe("preflight");

  await fireEvent.click(screen.getByRole("button", { name: "Refresh preview" }));
  expect(await screen.findByText("Records")).toBeTruthy();
  expect(screen.queryByRole("alert")).toBeNull();
  expect(upload).toHaveBeenCalledTimes(1);
  expect(preflight).toHaveBeenNthCalledWith(
    2,
    "session",
    upload.mock.calls[0][3],
    "dat-concordance-v1",
    "",
    "utf-8",
    expect.any(AbortSignal),
  );
  await fireEvent.click(screen.getByRole("button", { name: "Import package" }));
  expect(start).toHaveBeenNthCalledWith(
    2,
    "session",
    expect.objectContaining({ preflight_id: "refreshed-preflight", into: "/review" }),
    expect.any(AbortSignal),
  );
  expect(await screen.findByText("Package import")).toBeTruthy();
  expect(screen.queryByRole("button", { name: "Refresh preview" })).toBeNull();
});

it("shows blocking diagnostics and disables import", async () => {
  vi.spyOn(loadfile, "uploadPackageZIP").mockResolvedValue({
    container_id: "source",
    format: "zip",
    state: "sealed",
    sha256: "d".repeat(64),
    size: 3,
  });
  vi.spyOn(loadfile, "preflightPackageZIP").mockResolvedValue({
    ...preview,
    blocking: true,
    diagnostic_count: 1,
    diagnostics: [{ code: "missing_native", severity: "blocking", detail: "Native is missing" }],
  });
  render(LoadFileImportDrawer, props);
  await fireEvent.change(screen.getByLabelText("Choose load-file ZIP"), {
    target: { files: [new File(["zip"], "review.zip")] },
  });
  await fireEvent.click(screen.getByRole("button", { name: "Upload and preview" }));
  expect(await screen.findByText("Native is missing")).toBeTruthy();
  expect(
    (screen.getByRole("button", { name: "Import package" }) as HTMLButtonElement).disabled,
  ).toBe(true);
});

it("retries preflight with corrected settings and uploads again when the ZIP changes", async () => {
  vi.stubGlobal(
    "ResizeObserver",
    class {
      observe() {}
      unobserve() {}
      disconnect() {}
    },
  );
  Object.defineProperty(Element.prototype, "scrollIntoView", {
    configurable: true,
    value: vi.fn(),
  });
  const upload = vi
    .spyOn(loadfile, "uploadPackageZIP")
    .mockImplementation(async (_session, _channel, file, containerID) => ({
      container_id: containerID,
      format: "zip",
      state: "sealed",
      sha256: "d".repeat(64),
      size: file.size,
    }));
  const preflight = vi
    .spyOn(loadfile, "preflightPackageZIP")
    .mockRejectedValueOnce(new Error("Invalid source encoding"))
    .mockResolvedValue(preview);
  render(LoadFileImportDrawer, props);
  await fireEvent.change(screen.getByLabelText("Choose load-file ZIP"), {
    target: { files: [new File(["zip"], "review.zip")] },
  });
  await fireEvent.click(screen.getByRole("button", { name: "Upload and preview" }));
  expect((await screen.findByRole("alert")).textContent).toBe("Invalid source encoding");
  const firstID = upload.mock.calls[0][3];
  expect(preflight).toHaveBeenNthCalledWith(
    1,
    "session",
    firstID,
    "dat-concordance-v1",
    "",
    "utf-8",
    expect.any(AbortSignal),
  );

  await fireEvent.click(screen.getByRole("combobox", { name: "Source encoding: UTF-8" }));
  await fireEvent.click(screen.getByRole("option", { name: "Windows-1252" }));
  await fireEvent.click(screen.getByRole("button", { name: "Upload and preview" }));
  expect(await screen.findByText("Package preview")).toBeTruthy();
  expect(screen.queryByRole("alert")).toBeNull();
  expect(upload).toHaveBeenCalledTimes(1);
  expect(preflight).toHaveBeenNthCalledWith(
    2,
    "session",
    firstID,
    "dat-concordance-v1",
    "",
    "windows-1252",
    expect.any(AbortSignal),
  );

  const replacement = new File(["new zip"], "replacement.zip");
  await fireEvent.change(screen.getByLabelText("Choose load-file ZIP"), {
    target: { files: [replacement] },
  });
  expect(screen.queryByText("Package preview")).toBeNull();
  await fireEvent.click(screen.getByRole("button", { name: "Upload and preview" }));
  expect(await screen.findByText("Package preview")).toBeTruthy();
  expect(upload).toHaveBeenCalledTimes(2);
  const nextID = upload.mock.calls[1][3];
  expect(nextID).not.toBe(firstID);
  expect(upload).toHaveBeenNthCalledWith(
    2,
    "session",
    props.channel,
    replacement,
    nextID,
    expect.any(AbortSignal),
    expect.any(Function),
  );
  expect(preflight).toHaveBeenNthCalledWith(
    3,
    "session",
    nextID,
    "dat-concordance-v1",
    "",
    "windows-1252",
    expect.any(AbortSignal),
  );
});

it("waits for each status reply and drops the one a new source makes stale", async () => {
  vi.useFakeTimers();
  vi.spyOn(loadfile, "uploadPackageZIP").mockResolvedValue({
    container_id: "source",
    format: "zip",
    state: "sealed",
    sha256: "d".repeat(64),
    size: 3,
  });
  vi.spyOn(loadfile, "preflightPackageZIP").mockResolvedValue(preview);
  const running = {
    operation_id: "operation",
    job_id: "job",
    package_id: "package",
    preflight_id: "preflight",
    state: "running",
    committed: 0,
    total: 2,
    gap_count: 0,
    gaps: [],
    created_at: "now",
    updated_at: "now",
  };
  vi.spyOn(loadfile, "startPackageImport").mockResolvedValue(running);
  const replies: {
    resolve: (job: typeof running) => void;
    reject: (cause: Error) => void;
  }[] = [];
  const read = vi
    .spyOn(loadfile, "readPackageImport")
    .mockImplementation(
      () => new Promise<typeof running>((resolve, reject) => replies.push({ resolve, reject })),
    );
  render(LoadFileImportDrawer, props);
  const choose = (file: string) =>
    fireEvent.change(screen.getByLabelText("Choose load-file ZIP"), {
      target: { files: [new File(["zip"], file)] },
    });
  await choose("review.zip");
  await fireEvent.click(screen.getByRole("button", { name: "Upload and preview" }));
  await vi.advanceTimersByTimeAsync(0);
  await fireEvent.click(screen.getByRole("button", { name: "Import package" }));
  await vi.advanceTimersByTimeAsync(1000);
  replies[0].reject(new Error("Status read failed"));
  await vi.advanceTimersByTimeAsync(3000);
  expect(read).toHaveBeenCalledTimes(2);
  expect(screen.getByRole("alert").textContent).toBe("Status read failed");
  replies[1].resolve(running);
  await vi.advanceTimersByTimeAsync(1000);
  expect(screen.queryByRole("alert")).toBeNull();
  expect(read).toHaveBeenCalledTimes(3);

  await choose("second.zip");
  replies[2].resolve({ ...running, state: "complete" });
  await vi.advanceTimersByTimeAsync(5000);
  expect(screen.queryByRole("region", { name: "Import report" })).toBeNull();
  expect(read).toHaveBeenCalledTimes(3);
});
