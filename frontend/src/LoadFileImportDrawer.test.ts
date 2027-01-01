import { afterEach, expect, it, vi } from "vite-plus/test";
import { cleanup, fireEvent, render, screen } from "@testing-library/svelte";
import type { PackageImportJob } from "./generated/docbank.js";
import * as loadfile from "./loadfile.js";
import { APIError } from "./api-transport.js";
import LoadFileImportDrawer from "./LoadFileImportDrawer.svelte";

afterEach(() => {
  localStorage.clear();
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

it("requires a successful review before starting the durable import", async () => {
  vi.spyOn(loadfile, "uploadPackageZIP").mockResolvedValue({
    container_id: "source",
    format: "zip",
    state: "sealed",
    sha256: "d".repeat(64),
    size: 3,
  });
  vi.spyOn(loadfile, "preflightPackageZIP").mockResolvedValue(preview);
  const start = vi.spyOn(loadfile, "startPackageImport").mockResolvedValue({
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
  });
  render(LoadFileImportDrawer, props);
  await fireEvent.change(screen.getByLabelText("Choose load-file ZIP"), {
    target: { files: [new File(["zip"], "review.zip")] },
  });
  expect(screen.queryByRole("button", { name: "Import package" })).toBeNull();
  await fireEvent.click(screen.getByRole("button", { name: "Upload and preview" }));
  expect(await screen.findByText("2")).toBeTruthy();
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
  expect(await screen.findByText("Package import")).toBeTruthy();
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

it("shows one busy state per check, without the finished upload's progress", async () => {
  vi.spyOn(loadfile, "uploadPackageZIP").mockImplementation(async (...args) => {
    args[5]("Uploading package", { processed: 3, total: 3 });
    return { container_id: "source", format: "zip", state: "sealed", sha256: "d", size: 3 };
  });
  let finish!: (value: typeof preview) => void;
  vi.spyOn(loadfile, "preflightPackageZIP").mockImplementation(
    () => new Promise((resolve) => (finish = resolve)),
  );
  render(LoadFileImportDrawer, props);
  await fireEvent.change(screen.getByLabelText("Choose load-file ZIP"), {
    target: { files: [new File(["zip"], "review.zip")] },
  });
  await fireEvent.click(screen.getByRole("button", { name: "Upload and preview" }));
  // The line's spinner is a status of its own, with no text.
  const lines = () =>
    screen.getAllByRole("status").flatMap((node) => node.textContent?.trim() || []);
  await vi.waitFor(() => expect(lines()).toEqual(["Checking package"]));
  finish(preview);
  await screen.findByText("2");

  await fireEvent.click(screen.getByRole("button", { name: "Refresh preview" }));
  const busy = screen.getByRole("button", { name: "Checking package" });
  expect(busy.getAttribute("aria-busy")).toBe("true");
  expect(screen.getAllByRole("status")).toHaveLength(1);
  expect(screen.queryByText(/ of /)).toBeNull();
  finish(preview);
  await screen.findByRole("button", { name: "Refresh preview" });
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
    resolve: (job: PackageImportJob) => void;
    reject: (cause: Error) => void;
  }[] = [];
  const read = vi
    .spyOn(loadfile, "readPackageImport")
    .mockImplementation(
      () => new Promise<PackageImportJob>((resolve, reject) => replies.push({ resolve, reject })),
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
  const hint = "The last attempt ran out of disk space.";
  replies[1].resolve({ ...running, state: "queued", failure_hint: hint });
  await vi.advanceTimersByTimeAsync(1000);
  expect(screen.queryByRole("alert")).toBeNull();
  expect(read).toHaveBeenCalledTimes(3);

  expect(screen.getByText(hint)).toBeTruthy();
  replies[2].resolve(running);
  await vi.advanceTimersByTimeAsync(1000);
  expect(screen.queryByText(hint)).toBeNull();

  await choose("second.zip");
  replies[3].resolve({ ...running, state: "complete" });
  await vi.advanceTimersByTimeAsync(5000);
  expect(screen.queryByRole("region", { name: "Import report" })).toBeNull();
  expect(read).toHaveBeenCalledTimes(4);
});

it("keeps typed package details when Escape closes the drawer, until the import starts", async () => {
  vi.spyOn(loadfile, "uploadPackageZIP").mockResolvedValue({
    container_id: "source",
    format: "zip",
    state: "sealed",
    sha256: "d".repeat(64),
    size: 3,
  });
  vi.spyOn(loadfile, "preflightPackageZIP").mockResolvedValue(preview);
  vi.spyOn(loadfile, "startPackageImport").mockResolvedValue({
    operation_id: "operation",
    job_id: "job",
    package_id: "package",
    preflight_id: "preflight",
    state: "complete",
    committed: 2,
    total: 2,
    gap_count: 0,
    gaps: [],
    created_at: "now",
    updated_at: "now",
  });
  const open = async (file: string) => {
    const view = render(LoadFileImportDrawer, { ...props, onclose: () => view.unmount() });
    await fireEvent.change(screen.getByLabelText("Choose load-file ZIP"), {
      target: { files: [new File(["zip"], file)] },
    });
    await fireEvent.click(screen.getByRole("button", { name: "Upload and preview" }));
    await screen.findByLabelText("Package name");
  };
  const value = (label: string) => screen.getByLabelText<HTMLInputElement>(label).value;
  const escape = () => fireEvent.keyDown(document.body, { key: "Escape" });

  await open("review.zip");
  await fireEvent.input(screen.getByLabelText("Package name"), { target: { value: "harbor-01" } });
  await fireEvent.input(screen.getByLabelText("Sending party"), { target: { value: "Quay LLP" } });
  await escape();
  expect(screen.queryByRole("dialog")).toBeNull();

  await open("other.zip");
  expect([value("Package name"), value("Sending party")]).toEqual(["other", ""]);
  await escape();

  await open("review.zip");
  expect([value("Package name"), value("Sending party")]).toEqual(["harbor-01", "Quay LLP"]);
  await fireEvent.click(screen.getByRole("button", { name: "Import package" }));
  await screen.findByText("Import complete");
  await escape();

  await open("review.zip");
  expect([value("Package name"), value("Sending party")]).toEqual(["review", ""]);
});

it("keeps details another tab typed for the same file", async () => {
  vi.spyOn(loadfile, "uploadPackageZIP").mockResolvedValue({
    container_id: "source",
    format: "zip",
    state: "sealed",
    sha256: "d".repeat(64),
    size: 3,
  });
  vi.spyOn(loadfile, "preflightPackageZIP").mockResolvedValue(preview);
  vi.spyOn(loadfile, "startPackageImport").mockResolvedValue({
    operation_id: "operation",
    job_id: "job",
    package_id: "package",
    preflight_id: "preflight",
    state: "complete",
    committed: 2,
    total: 2,
    gap_count: 0,
    gaps: [],
    created_at: "now",
    updated_at: "now",
  });
  const choose = async () => {
    const view = render(LoadFileImportDrawer, props);
    await fireEvent.change(screen.getByLabelText("Choose load-file ZIP"), {
      target: { files: [new File(["zip"], "review.zip")] },
    });
    await fireEvent.click(screen.getByRole("button", { name: "Upload and preview" }));
    await screen.findByLabelText("Package name");
    return view;
  };
  const view = await choose();
  await fireEvent.input(screen.getByLabelText("Sending party"), { target: { value: "Quay LLP" } });
  const key = Object.keys(localStorage).find((name) => name.includes("docbank-load-file"))!;
  localStorage.setItem(key, localStorage.getItem(key)!.replace("Quay LLP", "Harbor LLP"));
  await fireEvent.click(screen.getByRole("button", { name: "Import package" }));
  await screen.findByText("Import complete");
  view.unmount();
  await choose();
  expect(screen.getByLabelText("Sending party")).toHaveProperty("value", "Harbor LLP");
});
