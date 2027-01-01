import { afterEach, expect, it, vi } from "vite-plus/test";
import { cleanup, fireEvent, render, screen } from "@testing-library/svelte";
import { tick } from "svelte";
import * as api from "./api-transport.js";
import * as mailbox from "./mailbox.js";
import type { MailboxContainer as UnfinishedUpload } from "./generated/docbank.js";
import MailboxImportDrawer from "./MailboxImportDrawer.svelte";

const job = {
  id: "job",
  container_id: "source",
  container_sha256: "a".repeat(64),
  settings: { dialect: "mboxrd", destination_id: 1, label_tags: {} },
  state: "partial",
  checkpoint: 2,
  imported: 2,
  rejected: 0,
  pending: 0,
  canceled: 0,
  scanned_tail: false,
  collection_id: "collection",
  reason: "Segment limit reached",
  started_at: "2026-09-12T00:00:00Z",
};
// The drawer lists unfinished uploads beside its job requests.
function mockJobs(...replies: (unknown[] | Error)[]) {
  const jobs = vi.fn(async () => {
    const reply = replies.length > 1 ? replies.shift() : replies[0];
    if (reply instanceof Error) throw reply;
    return reply;
  });
  vi.spyOn(api, "sessionJSON").mockImplementation(async (path) =>
    path.endsWith("/containers") ? [] : jobs(),
  );
  return jobs;
}
const props = {
  session: "session",
  channel: { uploadMailboxChunk: vi.fn() },
  directory: {
    id: 1,
    name: "root",
    kind: "dir" as const,
    size: 0,
    revision: 1,
    created_at: "2026-09-12T00:00:00Z",
    modified_at: "2026-09-12T00:00:00Z",
  },
  onclose: vi.fn(),
  oncomplete: vi.fn(),
  onauthfailure: vi.fn(),
};
afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  vi.useRealTimers();
});
it("keeps an unscanned partial import distinct from complete and offers continuation", async () => {
  mockJobs([job]);
  render(MailboxImportDrawer, props);
  expect(await screen.findByText("Unscanned messages remain.")).toBeTruthy();
  expect(screen.getByRole("button", { name: "Continue import" })).toBeTruthy();
  expect(screen.queryByText("Import complete")).toBeNull();
});
it("shows the most recently started import regardless of its identifier", async () => {
  mockJobs([
    { ...job, id: "a-newest", started_at: "2026-09-13T00:00:00Z" },
    { ...job, id: "z-oldest" },
  ]);
  render(MailboxImportDrawer, props);
  expect(await screen.findByText("Import a-newest")).toBeTruthy();
});
it.each([{ jobs: [] }, { jobs: [{ ...job, state: "complete" }] }])(
  "does not poll without an active import: $jobs",
  async ({ jobs }) => {
    vi.useFakeTimers();
    const request = mockJobs(jobs);
    render(MailboxImportDrawer, props);
    await vi.advanceTimersByTimeAsync(5000);
    expect(request).toHaveBeenCalledTimes(1);
  },
);
it.each([
  { cancel: false, left: undefined },
  { cancel: true, left: "Cancel refused" },
])(
  "polls until the job finishes, then clears only the failed status read (cancel: $cancel)",
  async ({ cancel, left }) => {
    vi.useFakeTimers();
    const request = mockJobs(
      [{ ...job, state: "running" }],
      ...(cancel ? [new Error("Cancel refused")] : []),
      new Error("Status read failed"),
      [{ ...job, state: "complete", scanned_tail: true }],
    );
    const oncomplete = vi.fn();
    render(MailboxImportDrawer, { ...props, oncomplete });
    await vi.advanceTimersByTimeAsync(0);
    if (cancel) await fireEvent.click(screen.getByRole("button", { name: "Cancel import" }));
    await vi.advanceTimersByTimeAsync(1000);
    expect(screen.getByRole("alert").textContent?.trim()).toBe(left ?? "Status read failed");
    await vi.advanceTimersByTimeAsync(1000);
    await tick();
    expect(screen.getByText("Import complete")).toBeTruthy();
    expect(screen.queryByRole("alert")?.textContent?.trim()).toBe(left);
    expect(oncomplete).toHaveBeenCalledTimes(1);
    const requests = request.mock.calls.length;
    await vi.advanceTimersByTimeAsync(5000);
    expect(request).toHaveBeenCalledTimes(requests);
  },
);
async function previewMailbox(
  entryCount: number,
  uploads: UnfinishedUpload[] = [],
  jobsPage: (after: string | null) => unknown[] = () => [],
) {
  const requests: { id: string; container_id: string }[] = [];
  vi.spyOn(mailbox, "uploadMailboxArchive").mockResolvedValue({
    id: "source",
    sha256: "a".repeat(64),
    size: 3,
    format: "mbox",
    state: "sealed",
    chunks: [],
    manifest_sha256: "b".repeat(64),
  });
  vi.spyOn(api, "sessionJSON").mockImplementation(async (path, options) => {
    if (path.endsWith("/preview"))
      return {
        dialect: "mboxrd",
        entry_count: entryCount,
        entries: [],
        samples: [],
        has_more: true,
      };
    if (path.endsWith("/jobs")) {
      requests.push(JSON.parse(options.body as string));
      throw new Error("Try starting again");
    }
    if (path.includes("/jobs?"))
      return jobsPage(new URL(path, "http://vault.test").searchParams.get("after"));
    return path.endsWith("/containers") ? uploads : [];
  });
  render(MailboxImportDrawer, props);
  await fireEvent.change(screen.getByLabelText("Choose MBOX or Takeout ZIP"), {
    target: { files: [new File(["abc"], "mail.mbox")] },
  });
  await fireEvent.click(screen.getByRole("button", { name: "Upload and preview" }));
  return requests;
}
it.each([
  [1, "1 mailbox file"],
  [2, "2 mailbox files"],
] as const)("shows the mailbox file count: %i", async (count, label) => {
  await previewMailbox(count, [unfinished]);
  const preview = await screen.findByRole("region", { name: "Import preview" });
  const list = await screen.findByRole("region", { name: "Unfinished uploads" });
  expect(preview.compareDocumentPosition(list)).toBe(Node.DOCUMENT_POSITION_FOLLOWING);
  expect(preview.textContent?.replace(/\s+/g, " ")).toContain(`${label} · mboxrd`);
});
it("keeps a separate import identity when starting again after an error", async () => {
  const requests = await previewMailbox(1);
  await fireEvent.click(await screen.findByRole("button", { name: "Import messages" }));
  await screen.findByRole("alert");
  await fireEvent.click(screen.getByRole("button", { name: "Import messages" }));
  await vi.waitFor(() => expect(requests).toHaveLength(2));
  expect(requests[0].id).not.toBe("source");
  expect(requests[0]).toEqual(requests[1]);
});

const completed = { ...job, state: "complete", scanned_tail: true };
async function startImport() {
  await fireEvent.click(await screen.findByRole("button", { name: "Import messages" }));
}
it("asks before importing a completed mailbox again, including one on a later page", async () => {
  const others = Array.from({ length: 20 }, (_, index) => ({
    ...job,
    id: `partial-${index}`,
    container_sha256: "c".repeat(64),
  }));
  const requests = await previewMailbox(1, [], (after) =>
    after === "partial-19" ? [completed] : others,
  );
  await startImport();
  await fireEvent.click(await screen.findByRole("button", { name: "Cancel" }));
  expect(screen.queryByRole("dialog", { name: "Import this mailbox again?" })).toBeNull();
  expect(requests).toHaveLength(0);
  await startImport();
  await fireEvent.click(await screen.findByRole("button", { name: "Import again" }));
  await vi.waitFor(() => expect(requests).toHaveLength(1));
});
const added = "already added messages from this mailbox to this folder.";
it.each([
  ["a complete", {}, added],
  ["a partial", { state: "partial" }, added],
  ["a failed", { state: "failed" }, added],
  ["a canceled", { state: "canceled" }, added],
  ["a queued", { state: "queued", imported: 0 }, "is still queued."],
  ["a running", { state: "running" }, "is still running."],
])("asks after %s import", async (_, change, found) => {
  const requests = await previewMailbox(1, [], () => [{ ...completed, ...change }]);
  await startImport();
  const dialog = await screen.findByRole("dialog", { name: "Import this mailbox again?" });
  expect(dialog.textContent).toContain(
    `${found} Importing the mailbox again adds another copy of its messages and attachments.`,
  );
  expect(requests).toHaveLength(0);
});
it.each([
  ["a failed", { state: "failed", imported: 0 }],
  ["a canceled", { state: "canceled", imported: 0 }],
  ["an empty-handed partial", { state: "partial", imported: 0 }],
  ["another file's", { container_sha256: "c".repeat(64) }],
  ["another format's", { settings: { ...job.settings, dialect: "mboxo" } }],
  ["another folder's", { settings: { ...job.settings, destination_id: 2 } }],
])("imports without asking after %s import", async (_, change) => {
  const requests = await previewMailbox(1, [], () => [{ ...completed, ...change }]);
  await startImport();
  await vi.waitFor(() => expect(requests).toHaveLength(1));
  expect(screen.queryByRole("button", { name: "Import again" })).toBeNull();
});
it("retries its own import without asking when the first answer was lost", async () => {
  let saved: unknown[] = [];
  const requests = await previewMailbox(1, [], () => saved);
  await startImport();
  await screen.findByRole("alert");
  saved = [{ ...completed, id: requests[0]!.id }];
  await startImport();
  await vi.waitFor(() => expect(requests).toHaveLength(2));
  expect(screen.queryByRole("button", { name: "Import again" })).toBeNull();
});
it("asks on a second try when the mailbox was imported elsewhere in between", async () => {
  let saved: unknown[] = [];
  const requests = await previewMailbox(1, [], () => saved);
  await startImport();
  await screen.findByRole("alert");
  saved = [{ ...completed, id: "elsewhere" }];
  await startImport();
  expect(await screen.findByRole("dialog", { name: "Import this mailbox again?" })).toBeTruthy();
  expect(requests).toHaveLength(1);
});

const unfinished: UnfinishedUpload = {
  id: "earlier",
  sha256: "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad",
  size: 64 * 1024 ** 2 + 3,
  format: "mbox",
  state: "uploading",
  created_at: "2026-09-12T00:00:00Z",
  manifest_sha256: "",
  owner: "vault:synthetic",
  chunks: [],
};
function mockUnfinished(upload: UnfinishedUpload) {
  let uploads = [upload];
  const remove = vi.fn();
  vi.spyOn(api, "sessionJSON").mockImplementation(async (path, options) => {
    if (options.method === "DELETE") {
      remove(path, options);
      uploads = [];
    }
    if (!path.endsWith("/containers")) return [];
    return options.method === "POST" ? upload : uploads;
  });
  return { remove };
}
async function chooseAndUpload(file: File) {
  await fireEvent.change(screen.getByLabelText("Choose MBOX or Takeout ZIP"), {
    target: { files: [file] },
  });
  await fireEvent.click(screen.getByRole("button", { name: "Upload and preview" }));
}
it("discards an unfinished upload and removes its row", async () => {
  const other = { ...unfinished, id: "other", sha256: "3f9a1c2e".repeat(8) };
  const changed = { ...unfinished, sha256: "0badcafe".repeat(8) };
  const replacement = { ...changed, created_at: "2026-09-13T00:00:00Z" };
  let uploads = [unfinished, other];
  const deleted = vi.fn();
  vi.spyOn(api, "sessionJSON").mockImplementation(async (path, options) => {
    if (options.method === "DELETE") {
      deleted(path, options);
      uploads = [];
    }
    return path.endsWith("/containers") ? uploads : [];
  });
  render(MailboxImportDrawer, props);
  const rows = await screen.findAllByRole("listitem");
  expect(rows.map((row) => row.textContent?.replace(/\s+/g, " "))).toEqual([
    expect.stringContaining("MBOX · ba7816bf 0 B of 64.0 MiB"),
    expect.stringContaining("MBOX · 3f9a1c2e 0 B of 64.0 MiB"),
  ]);
  expect(screen.getByRole("button", { name: /^Discard upload 3f9a1c2e,/ })).toBeTruthy();
  // Each click is on a row whose ID now belongs to another upload.
  uploads = [changed];
  await fireEvent.click(screen.getByRole("button", { name: /^Discard upload ba7816bf,/ }));
  const stale = await screen.findByRole("button", { name: /^Discard upload 0badcafe,/ });
  const before = stale.getAttribute("aria-label");
  uploads = [replacement];
  await fireEvent.click(stale);
  await vi.waitFor(() => expect(stale.getAttribute("aria-label")).not.toBe(before));
  expect(deleted).not.toHaveBeenCalled();
  await fireEvent.click(stale);
  await vi.waitFor(() => expect(screen.queryByText("Unfinished uploads")).toBeNull());
  expect(deleted).toHaveBeenCalledWith("/api/v1/mailbox/containers/earlier", {
    session: "session",
    method: "DELETE",
  });
});
it("cancels a resumed upload under its original ID", async () => {
  const { remove } = mockUnfinished({ ...unfinished, size: 3 });
  const uploadMailboxChunk = vi.fn(() => new Promise<void>(() => {}));
  render(MailboxImportDrawer, { ...props, channel: { uploadMailboxChunk } });
  await chooseAndUpload(new File(["abc"], "mail.mbox"));
  await vi.waitFor(() => expect(uploadMailboxChunk).toHaveBeenCalled());
  await fireEvent.click(screen.getByRole("button", { name: "Cancel upload" }));
  await vi.waitFor(() =>
    expect(remove).toHaveBeenCalledWith("/api/v1/mailbox/containers/earlier", {
      session: "session",
      method: "DELETE",
    }),
  );
});
it("discards an upload canceled before its create request is answered", async () => {
  const deleted: string[] = [];
  let declared = "";
  vi.spyOn(api, "sessionJSON").mockImplementation(async (path, options) => {
    if (options.method === "DELETE") {
      deleted.push(path);
      throw new api.APIError("mailbox container not found", 404, "not_found");
    }
    if (!path.endsWith("/containers") || options.method !== "POST") return [];
    declared = (JSON.parse(options.body as string) as { id: string }).id;
    return new Promise((_, reject) =>
      options.signal?.addEventListener("abort", () =>
        reject(new DOMException("Aborted", "AbortError")),
      ),
    );
  });
  render(MailboxImportDrawer, props);
  await chooseAndUpload(new File(["abc"], "mail.mbox"));
  await vi.waitFor(() => expect(declared).not.toBe(""));
  await fireEvent.click(screen.getByRole("button", { name: "Cancel upload" }));
  await vi.waitFor(() => expect(deleted).toEqual([`/api/v1/mailbox/containers/${declared}`]));
  await new Promise((resolve) => setTimeout(resolve));
  expect(screen.queryByRole("alert")).toBeNull();
});
it.each([
  [
    'you already have 2 unfinished uploads: "a", "b"; finish or discard one, or wait for one to expire 24 hours after it started',
    "Finish or discard an unfinished upload below, then try again.",
  ],
  [
    "2 mailbox imports are already queued or running; try again when one finishes",
    "2 mailbox imports are already queued or running; try again when one finishes",
  ],
])("shows a refused upload as: %s", async (refusal, shown) => {
  mockUnfinished(unfinished);
  vi.spyOn(mailbox, "uploadMailboxArchive").mockRejectedValue(new Error(refusal));
  render(MailboxImportDrawer, props);
  await screen.findByText("Unfinished uploads");
  await chooseAndUpload(new File(["abc"], "mail.mbox"));
  await vi.waitFor(() => expect(screen.getByRole("alert").textContent).toBe(shown));
});
it("shows no error when Discard is double-clicked", async () => {
  let uploads = [unfinished];
  let deletes = 0;
  vi.spyOn(api, "sessionJSON").mockImplementation(async (path, options) => {
    if (options.method === "DELETE") {
      uploads = [];
      if (++deletes > 1) throw new api.APIError("mailbox container not found", 404, "not_found");
    }
    return path.endsWith("/containers") ? uploads : [];
  });
  render(MailboxImportDrawer, props);
  const button = await screen.findByRole("button", { name: /^Discard upload/ });
  button.click();
  button.click();
  await vi.waitFor(() => expect(deletes).toBe(2));
  await new Promise((resolve) => setTimeout(resolve));
  expect(screen.queryByText("Unfinished uploads")).toBeNull();
  expect(screen.queryByRole("alert")).toBeNull();
});
it("keeps the discard error and the list when the following refresh fails", async () => {
  let down = false;
  const request = vi.spyOn(api, "sessionJSON").mockImplementation(async (path, options) => {
    if (options.method === "DELETE") {
      down = true;
      throw new api.APIError("discard refused", 409, "conflict");
    }
    if (!path.endsWith("/containers")) return [];
    if (down) throw new Error("list unavailable");
    return [unfinished];
  });
  render(MailboxImportDrawer, props);
  await fireEvent.click(await screen.findByRole("button", { name: /^Discard upload/ }));
  await vi.waitFor(() => expect(down).toBe(true));
  await new Promise((resolve) => setTimeout(resolve));
  expect(screen.getByRole("alert").textContent).toBe("discard refused");
  expect(screen.getByText("Unfinished uploads")).toBeTruthy();
  expect(request.mock.calls.filter(([path]) => path.endsWith("/containers"))).toHaveLength(3);
});

it("shows rejected messages with subject, sender, date, and reason, and loads more pages", async () => {
  const firstPage = Array.from({ length: 20 }, (_, i) => ({
    job_id: "job",
    ordinal: i + 1,
    outcome: "rejected",
    reason: i === 0 ? "message exceeds the 128 MiB size limit" : "message is empty",
    subject: i === 0 ? "Large report" : "",
    from: i === 0 ? "finance@example.test" : "sender@example.test",
    date: "Sat, 12 Sep 2026 10:00:00 +0000",
    location: {
      container_id: "source",
      entry: "source.mbox",
      entry_index: 0,
      entry_sha256: "a".repeat(64),
      sequence: i + 1,
      start: 0,
      end: 10,
      separator: "From sender@example.test Sat Sep 12 10:00:00 2026\n",
      raw_sha256: "a".repeat(64),
      eml_sha256: "b".repeat(64),
      eml_size: 10,
      labels: [],
    },
  }));
  const secondPage = [
    {
      ...firstPage[0]!,
      ordinal: 21,
      subject: "Final rejected",
      from: "ops@example.test",
      reason: "message has too many MIME parts",
    },
  ];
  const calls: string[] = [];
  vi.spyOn(api, "sessionJSON").mockImplementation(async (path) => {
    calls.push(path);
    if (path.endsWith("/containers")) return [];
    if (path.includes("/jobs?"))
      return [
        {
          ...job,
          state: "partial",
          scanned_tail: true,
          rejected: 21,
          reason: "All occurrences scanned; some messages were rejected.",
        },
      ];
    if (path.includes("/occurrences?")) {
      return path.includes("after=20") ? secondPage : firstPage;
    }
    return [];
  });
  render(MailboxImportDrawer, props);
  const region = await screen.findByRole("region", { name: "Rejected messages" });
  expect(await screen.findByText("Large report")).toBeTruthy();
  expect(region.textContent).toContain("finance@example.test · Sat, 12 Sep 2026 10:00:00 +0000");
  expect(region.textContent).toContain("message exceeds the 128 MiB size limit");
  expect(region.textContent).toContain("(No subject)");
  expect(calls).toContain("/api/v1/mailbox/jobs/job/occurrences?outcome=rejected&limit=20");

  await fireEvent.click(screen.getByRole("button", { name: "Show more" }));
  expect(await screen.findByText("Final rejected")).toBeTruthy();
  expect(region.textContent).toContain("message has too many MIME parts");
  expect(calls).toContain(
    "/api/v1/mailbox/jobs/job/occurrences?outcome=rejected&limit=20&after=20",
  );
  expect(screen.queryByRole("button", { name: "Show more" })).toBeNull();
});

it("clears previous rejected messages when switching to another import whose fetch fails", async () => {
  const jobA = {
    ...job,
    id: "job-a",
    started_at: "2026-09-13T00:00:00Z",
    state: "partial",
    scanned_tail: true,
    rejected: 21,
  };
  const jobB = {
    ...job,
    id: "job-b",
    started_at: "2026-09-12T00:00:00Z",
    state: "partial",
    scanned_tail: true,
    rejected: 2,
  };
  const pageA = Array.from({ length: 20 }, (_, i) => ({
    job_id: "job-a",
    ordinal: i + 1,
    outcome: "rejected",
    reason: "message is empty",
    subject: `Job A message ${i + 1}`,
    from: "a@example.test",
    date: "Sat, 12 Sep 2026 10:00:00 +0000",
    location: {
      container_id: "source",
      entry: "source.mbox",
      entry_index: 0,
      entry_sha256: "a".repeat(64),
      sequence: i + 1,
      start: 0,
      end: 10,
      separator: "From a@example.test Sat Sep 12 10:00:00 2026\n",
      raw_sha256: "a".repeat(64),
      eml_sha256: "b".repeat(64),
      eml_size: 10,
      labels: [],
    },
  }));
  let failJobB = true;
  vi.spyOn(api, "sessionJSON").mockImplementation(async (path) => {
    if (path.endsWith("/containers")) return [];
    if (path.includes("/jobs?")) return [jobA, jobB];
    if (path.includes("/jobs/job-a/occurrences")) return pageA;
    if (path.includes("/jobs/job-b/occurrences")) {
      if (failJobB) throw new Error("Occurrences unavailable");
      return [
        {
          ...pageA[0]!,
          job_id: "job-b",
          ordinal: 1,
          subject: "Job B rejected message",
          reason: "message has too many MIME parts",
        },
      ];
    }
    return [];
  });
  render(MailboxImportDrawer, props);
  expect(await screen.findByText("Job A message 1")).toBeTruthy();
  expect(screen.getByRole("button", { name: "Show more" })).toBeTruthy();

  const showButtons = screen.getAllByRole("button", { name: "Show" });
  await fireEvent.click(showButtons[1]!);
  expect(await screen.findByText("Occurrences unavailable")).toBeTruthy();
  expect(screen.queryByText("Job A message 1")).toBeNull();
  expect(screen.queryByRole("button", { name: "Show more" })).toBeNull();

  failJobB = false;
  await fireEvent.click(screen.getByRole("button", { name: "Retry" }));
  expect(await screen.findByText("Job B rejected message")).toBeTruthy();
  expect(screen.queryByText("Occurrences unavailable")).toBeNull();
  expect(screen.queryByRole("button", { name: "Retry" })).toBeNull();
});

it("preserves expanded rejection pages when a running import reports more rejections", async () => {
  vi.useFakeTimers();
  let rejectedTotal = 21;
  const makeRow = (ordinal: number) => ({
    job_id: "job",
    ordinal,
    outcome: "rejected",
    reason: "message is empty",
    subject: `Rejected #${ordinal}`,
    from: "sender@example.test",
    date: "Sat, 12 Sep 2026 10:00:00 +0000",
    location: {
      container_id: "source",
      entry: "source.mbox",
      entry_index: 0,
      entry_sha256: "a".repeat(64),
      sequence: ordinal,
      start: 0,
      end: 10,
      separator: "From sender@example.test Sat Sep 12 10:00:00 2026\n",
      raw_sha256: "a".repeat(64),
      eml_sha256: "b".repeat(64),
      eml_size: 10,
      labels: [],
    },
  });
  vi.spyOn(api, "sessionJSON").mockImplementation(async (path) => {
    if (path.endsWith("/containers")) return [];
    if (path.includes("/jobs?"))
      return [{ ...job, state: "running", scanned_tail: false, rejected: rejectedTotal }];
    if (path.includes("/occurrences?")) {
      if (path.includes("after=20")) return [makeRow(21)];
      if (path.includes("after=21")) return [makeRow(22)];
      return Array.from({ length: 20 }, (_, i) => makeRow(i + 1));
    }
    return [];
  });
  render(MailboxImportDrawer, props);
  await vi.advanceTimersByTimeAsync(0);
  expect(screen.getByText("Rejected #1")).toBeTruthy();

  await fireEvent.click(screen.getByRole("button", { name: "Show more" }));
  await vi.advanceTimersByTimeAsync(0);
  expect(screen.getByText("Rejected #21")).toBeTruthy();
  expect(screen.queryByRole("button", { name: "Show more" })).toBeNull();

  rejectedTotal = 22;
  await vi.advanceTimersByTimeAsync(1000);
  await tick();
  // Page 2 stays visible and Show more reappears for the new rejection.
  expect(screen.getByText("Rejected #21")).toBeTruthy();
  expect(screen.getByRole("button", { name: "Show more" })).toBeTruthy();

  await fireEvent.click(screen.getByRole("button", { name: "Show more" }));
  await vi.advanceTimersByTimeAsync(0);
  expect(screen.getByText("Rejected #22")).toBeTruthy();
});

it("retries a failed automatic rejection append without discarding loaded rows", async () => {
  vi.useFakeTimers();
  let rejectedTotal = 1;
  let failAppend = true;
  const calls: string[] = [];
  const makeRow = (ordinal: number) => ({
    job_id: "job",
    ordinal,
    outcome: "rejected",
    reason: "message is empty",
    subject: `Rejected #${ordinal}`,
    from: "sender@example.test",
    date: "Sat, 12 Sep 2026 10:00:00 +0000",
    location: {
      container_id: "source",
      entry: "source.mbox",
      entry_index: 0,
      entry_sha256: "a".repeat(64),
      sequence: ordinal,
      start: 0,
      end: 10,
      separator: "From sender@example.test Sat Sep 12 10:00:00 2026\n",
      raw_sha256: "a".repeat(64),
      eml_sha256: "b".repeat(64),
      eml_size: 10,
      labels: [],
    },
  });
  vi.spyOn(api, "sessionJSON").mockImplementation(async (path) => {
    calls.push(path);
    if (path.endsWith("/containers")) return [];
    if (path.includes("/jobs?"))
      return [{ ...job, state: "running", scanned_tail: false, rejected: rejectedTotal }];
    if (path.includes("/occurrences?")) {
      if (path.includes("after=1")) {
        if (failAppend) throw new Error("Append failed");
        return [makeRow(2)];
      }
      return [makeRow(1)];
    }
    return [];
  });
  render(MailboxImportDrawer, props);
  await vi.advanceTimersByTimeAsync(0);
  expect(screen.getByText("Rejected #1")).toBeTruthy();

  rejectedTotal = 2;
  await vi.advanceTimersByTimeAsync(1000);
  await tick();
  expect(screen.getByText("Append failed")).toBeTruthy();
  expect(screen.getByText("Rejected #1")).toBeTruthy();

  failAppend = false;
  await fireEvent.click(screen.getByRole("button", { name: "Retry" }));
  await vi.advanceTimersByTimeAsync(0);
  expect(screen.getByText("Rejected #1")).toBeTruthy();
  expect(screen.getByText("Rejected #2")).toBeTruthy();
  expect(screen.queryByText("Append failed")).toBeNull();
  expect(
    calls.filter(
      (p) => p === "/api/v1/mailbox/jobs/job/occurrences?outcome=rejected&limit=20&after=1",
    ),
  ).toHaveLength(2);
});
