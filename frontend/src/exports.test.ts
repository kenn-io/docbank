import { afterEach, expect, it, vi } from "vite-plus/test";
import {
  copyExportMembers,
  retryExportRequest,
  sealExportSource,
  parseExportJob,
  parseExportPlan,
  parseExportPreview,
  readExportEvents,
  exportTicket,
  offerExportDownload,
  safeExportBasename,
  validateExportOptions,
  sealPhotoExportSource,
} from "./exports.js";
import { APIError } from "./api-transport.js";
import { snapshotMemberHash } from "./snapshots.js";

const id = "11111111-1111-4111-8111-111111111111";
const planID = "22222222-2222-4222-8222-222222222222";
const jobID = "33333333-3333-4333-8333-333333333333";
const hash = "a".repeat(64);
const future = "2099-01-01T00:00:00Z";
const source = {
  id,
  request_sha256: hash,
  kind: "explicit",
  state: "sealed",
  member_hash: hash,
  total: 1,
  source_bytes: 12,
  created_at: "2026-01-01T00:00:00Z",
  expires_at: future,
};
const plan = {
  format: "docbank-bundle-v1",
  id: planID,
  vault_id: id,
  toolchain: "go1.27",
  source,
  roles: [{ role: "original" }],
  fingerprint: hash,
  total: 1,
  role_entries: 1,
  role_bytes: 12,
  metadata_bytes: 100,
  created_at: source.created_at,
  expires_at: future,
};
const queued = {
  id: jobID,
  plan_id: planID,
  fingerprint: hash,
  state: "queued",
  sequence: 1,
  completed_roles: 0,
  completed_bytes: 0,
  attempt: 0,
  created_at: source.created_at,
  deadline: future,
  expires_at: future,
};
const complete = {
  ...queued,
  state: "completed",
  sequence: 8,
  completed_roles: 1,
  completed_bytes: 12,
  receipt: {
    format: "docbank-bundle-v1",
    plan_fingerprint: hash,
    sha256: "b".repeat(64),
    size: 512,
    entries: 4,
  },
};
function events(lines: string[]) {
  return new Response(lines.join("\n") + "\n", {
    headers: { "Content-Type": "application/x-ndjson" },
  });
}
afterEach(() => {
  vi.restoreAllMocks();
  document.querySelector('meta[name="docbank-base-path"]')?.remove();
});

it("copies exact content members, drops observed mutation revisions, and rejects duplicates and unsafe sizes", () => {
  const members = [{ node_id: 1, content_version_id: id, blob_hash: hash, size: 12, revision: 99 }];
  expect(copyExportMembers(members)).toEqual([
    { node_id: 1, version_id: id, sha256: hash, size: 12 },
  ]);
  expect(() => copyExportMembers([...members, ...members])).toThrow();
  expect(() =>
    copyExportMembers([{ ...members[0]!, size: Number.MAX_SAFE_INTEGER + 1 }]),
  ).toThrow();
  expect(() => copyExportMembers([])).toThrow();
});

it("retries the same 1001-member source and chunks after response loss and verifies the seal", async () => {
  const members = Array.from({ length: 1001 }, (_, i) => ({
    node_id: i + 1,
    version_id: id,
    sha256: hash,
    size: 1,
  }));
  const memberHash = await snapshotMemberHash(
    members.map((m) => ({ node_id: m.node_id, content_version_id: m.version_id })),
  );
  let sourceCalls = 0;
  const chunks: number[] = [];
  vi.spyOn(globalThis, "fetch").mockImplementation(async (url, init) => {
    const path = String(url);
    const body = JSON.parse(String(init?.body));
    if (path.endsWith("/sources")) {
      expect(body).toEqual({
        operation_id: id,
        kind: "upload",
        total: 1001,
        member_hash: memberHash,
      });
      if (++sourceCalls === 1) throw new TypeError("response lost");
      return Response.json({
        ...source,
        kind: "upload",
        state: "uploading",
        total: 1001,
        source_bytes: 0,
        member_hash: memberHash,
      });
    }
    if (path.includes("/chunks/")) {
      chunks.push(body.members.length);
      if (chunks.length === 1) throw new TypeError("chunk response lost");
      return new Response(null, { status: 204 });
    }
    return Response.json({
      ...source,
      kind: "upload",
      total: 1001,
      source_bytes: 1001,
      member_hash: memberHash,
    });
  });
  const sealed = await sealExportSource("session", members, id, new AbortController().signal);
  expect(sealed.total).toBe(1001);
  expect(chunks).toEqual([1000, 1000, 1]);
});

it("rejects plan/source disagreement, unsafe progress, missing completion receipt and wrong receipt identity", () => {
  expect(parseExportPlan(plan, source, plan.roles, planID).fingerprint).toBe(hash);
  expect(() => parseExportPlan({ ...plan, total: 2 }, source, plan.roles, planID)).toThrow();
  expect(() => parseExportJob({ ...queued, sequence: 1.5 }, plan, jobID)).toThrow();
  expect(() => parseExportJob({ ...complete, receipt: undefined }, plan, jobID)).toThrow();
  expect(() =>
    parseExportJob({ ...complete, receipt: { ...complete.receipt, entries: 3 } }, plan, jobID),
  ).toThrow();
  expect(() => parseExportJob({ ...queued, completed_bytes: 13 }, plan, jobID)).toThrow();
  expect(() => parseExportJob({ ...queued, plan_id: id }, plan, jobID)).toThrow();
});

it("reconciles frozen availability against role files and total members", () => {
  const preview = {
    plan_id: planID,
    fingerprint: hash,
    member_hash: hash,
    total: 1,
    roles: [
      { role: "original", available_members: 1, unavailable_members: 0, files: 1, bytes: 12 },
    ],
  };
  expect(parseExportPreview(preview, plan).total).toBe(1);
  expect(() =>
    parseExportPreview(
      { ...preview, roles: [{ ...preview.roles[0], unavailable_members: 1 }] },
      plan,
    ),
  ).toThrow();
  expect(() =>
    parseExportPreview({ ...preview, roles: [{ ...preview.roles[0], bytes: 11 }] }, plan),
  ).toThrow();
});

it("accepts two text files for one document but rejects an available document with no file", () => {
  const policies = [{ role: "text" }];
  const textPlan = { ...plan, roles: policies, role_entries: 2 };
  const parsed = parseExportPlan(textPlan, source, policies, planID);
  const summary = { role: "text", available_members: 1, unavailable_members: 0, bytes: 12 };
  const preview = {
    plan_id: planID,
    fingerprint: hash,
    member_hash: hash,
    total: 1,
    roles: [{ ...summary, files: 2 }],
  };
  expect(parseExportPreview(preview, parsed).roles[0]?.files).toBe(2);
  expect(() =>
    parseExportPreview(
      { ...preview, roles: [{ ...summary, files: 0, bytes: 0 }] },
      { ...parsed, role_entries: 0, role_bytes: 0 },
    ),
  ).toThrow();
  const named = [{ role: "text", profile_fingerprint: hash }];
  const namedPlan = parseExportPlan({ ...textPlan, roles: named }, source, named, planID);
  expect(() => parseExportPreview(preview, namedPlan)).toThrow();
  const optional = [{ role: "text", allow_unavailable: true }];
  const nothing = {
    ...summary,
    available_members: 0,
    unavailable_members: 1,
    unavailable_reason: "none",
  };
  expect(() =>
    parseExportPreview(
      { ...preview, roles: [{ ...nothing, files: 2 }] },
      parseExportPlan({ ...textPlan, roles: optional }, source, optional, planID),
    ),
  ).toThrow();
});

it("accepts qualified PDF policies, mixed attachment availability and explicit collapsed volume counts", () => {
  const policies = [
    { role: "email_pdf", recipe_sha256: hash },
    { role: "attachment_pdf", recipe_sha256: hash, allow_unavailable: true },
  ];
  const batch = {
    ...plan,
    roles: policies,
    document_rows: 3,
    duplicate_policy: "collapse_exact_content",
    volume_limits: { roles: 1, role_bytes: 1024 },
    volumes: 1,
    counts: {
      messages: 1,
      attachments: 2,
      email_pdfs: 1,
      attachment_pdfs: 0,
      pages: 2,
      collapsed: 1,
      unavailable: 1,
      unavailable_inventories: 0,
    },
  };
  const parsed = parseExportPlan(batch, source, policies, planID, {
    duplicate_policy: "collapse_exact_content",
    volume_limits: batch.volume_limits,
  });
  expect(parsed.counts?.pages).toBe(2);
  const preview = {
    plan_id: planID,
    fingerprint: hash,
    member_hash: hash,
    total: 1,
    roles: [
      { role: "email_pdf", available_members: 1, unavailable_members: 0, files: 1, bytes: 12 },
      {
        role: "attachment_pdf",
        available_members: 1,
        unavailable_members: 1,
        files: 0,
        collapsed_files: 1,
        bytes: 0,
        unavailable_reason: "Unsupported child.",
      },
    ],
  };
  expect(parseExportPreview(preview, parsed).roles[1]?.collapsed_files).toBe(1);
  expect(() =>
    parseExportPlan({ ...batch, duplicate_policy: "preserve" }, source, policies, planID, {
      duplicate_policy: "collapse_exact_content",
      volume_limits: batch.volume_limits,
    }),
  ).toThrow();
  expect(() =>
    parseExportPlan(
      { ...batch, counts: { ...batch.counts, email_pdfs: 2 } },
      source,
      policies,
      planID,
      { duplicate_policy: "collapse_exact_content", volume_limits: batch.volume_limits },
    ),
  ).toThrow();
  expect(parseExportJob(complete, parsed, jobID).receipt?.entries).toBe(4);
});

it("accepts current-state gaps and byte-identical duplicates, never treats EOF as completion", async () => {
  const first = JSON.stringify({ delivery: "current_state", requested_after: 0, job: queued });
  const last = JSON.stringify({ delivery: "current_state", requested_after: 0, job: complete });
  vi.spyOn(globalThis, "fetch").mockResolvedValue(events([first, first, last]));
  const seen: number[] = [];
  const gaps: boolean[] = [];
  await readExportEvents(
    "session",
    plan,
    jobID,
    undefined,
    new AbortController().signal,
    (job, gap) => {
      seen.push(job.sequence);
      gaps.push(gap);
    },
  );
  expect(seen).toEqual([1, 8]);
  expect(gaps).toEqual([false, true]);
  vi.mocked(fetch).mockResolvedValue(events([last, last]));
  const published: string[] = [];
  await readExportEvents("s", plan, jobID, undefined, new AbortController().signal, (job) =>
    published.push(job.state),
  );
  expect(published).toEqual(["completed"]);
  vi.mocked(fetch).mockResolvedValue(events([first]));
  await expect(
    readExportEvents("session", plan, jobID, undefined, new AbortController().signal, () => {}),
  ).rejects.toThrow(/closed/);
});

it("rejects conflicting duplicates and backwards progress", async () => {
  const line = (job: unknown) =>
    JSON.stringify({ delivery: "current_state", requested_after: 0, job });
  for (const [content, error] of [
    [events([line(queued), line({ ...queued, state: "running" })]), /captured authority/],
    [events([line({ ...queued, sequence: 3 }), line(queued)]), /captured authority/],
  ] as const) {
    vi.spyOn(globalThis, "fetch").mockResolvedValue(content);
    await expect(
      readExportEvents("s", plan, jobID, undefined, new AbortController().signal, () => {}),
    ).rejects.toThrow(error);
  }
});

it("withholds publication after malformed trailing data", async () => {
  const last = JSON.stringify({ delivery: "current_state", requested_after: 0, job: complete });
  vi.spyOn(globalThis, "fetch").mockResolvedValue(events([last, "malformed"]));
  const published: string[] = [];
  await expect(
    readExportEvents("s", plan, jobID, undefined, new AbortController().signal, (job) =>
      published.push(job.state),
    ),
  ).rejects.toThrow();
  expect(published).toEqual([]);
});

it("requires exact receipt and native same-origin ticket and rejects unsafe basenames", async () => {
  for (const name of ["../x.zip", "CON.zip", "x\n.zip", "a/b.zip", "foo", ".zip", "x.zip "])
    expect(() => safeExportBasename(name)).toThrow();
  expect(safeExportBasename("Review.zip")).toBe("Review.zip");
  const url = `/api/daemon/web-download/file?ticket=${"a".repeat(43)}`;
  vi.spyOn(globalThis, "fetch").mockResolvedValue(
    Response.json({ url, receipt: complete.receipt }),
  );
  expect(
    (await exportTicket("s", plan, complete, "Review.zip", new AbortController().signal)).url,
  ).toBe(url);
  for (const bad of [
    "https://elsewhere.test/file",
    `${url}&other=1`,
    "//elsewhere.test/file",
    `${url}#fragment`,
  ]) {
    vi.mocked(fetch).mockResolvedValue(Response.json({ url: bad, receipt: complete.receipt }));
    await expect(
      exportTicket("s", plan, complete, "Review.zip", new AbortController().signal),
    ).rejects.toThrow();
  }
  vi.mocked(fetch).mockResolvedValue(
    Response.json({ url, receipt: { ...complete.receipt, size: 999 } }),
  );
  await expect(
    exportTicket("s", plan, complete, "Review.zip", new AbortController().signal),
  ).rejects.toThrow();
});

it.each(["", "/archive"])("offers archive downloads under mount %s", (basePath) => {
  const meta = document.createElement("meta");
  meta.name = "docbank-base-path";
  meta.content = basePath;
  document.head.append(meta);
  const clicked: { href: string | null; name: string }[] = [];
  vi.spyOn(HTMLAnchorElement.prototype, "click").mockImplementation(function (
    this: HTMLAnchorElement,
  ) {
    clicked.push({ href: this.getAttribute("href"), name: this.download });
  });
  offerExportDownload(
    {
      url: "/api/daemon/web-download/file?ticket=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
      receipt: complete.receipt,
    },
    "Review.zip",
  );
  expect(clicked).toEqual([
    {
      href: `${basePath}/api/daemon/web-download/file?ticket=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa`,
      name: "Review.zip",
    },
  ]);
});

it("sends an explicit attachment set without requiring the plan header to echo it", async () => {
  const { createExportPlan } = await import("./exports.js");
  const publications = [{ version_id: id, operation_id: "empty-second" }];
  const fetcher = vi.spyOn(globalThis, "fetch").mockImplementation(async (url, init) => {
    if (String(url).endsWith("/plans")) {
      expect(JSON.parse(String(init?.body)).publications).toEqual(publications);
      return Response.json(plan);
    }
    return Response.json({
      plan_id: planID,
      fingerprint: hash,
      member_hash: hash,
      total: 1,
      role_entries: 1,
      role_bytes: 12,
      expires_at: future,
      roles: [
        { role: "original", available_members: 1, unavailable_members: 0, files: 1, bytes: 12 },
      ],
    });
  });
  await expect(
    createExportPlan("s", source, plan.roles, planID, new AbortController().signal, {
      publications,
    }),
  ).resolves.toHaveProperty("plan.id", planID);
  expect(fetcher).toHaveBeenCalledTimes(2);
});

it("validates photo settings and binds source and plan requests", async () => {
  const photoSource = { ...source, kind: "photos" };
  const profile = {
    format: "jpeg",
    quality: 90,
    long_edge: 2048,
    include_metadata: true,
    remove_gps: true,
  };
  const photoPlan = {
    ...plan,
    source: photoSource,
    roles: [{ role: "photo_rendered" }],
    photo_render: profile,
  };
  expect(
    parseExportPlan(photoPlan, photoSource, photoPlan.roles, planID, { photo_render: profile })
      .photo_render,
  ).toEqual(profile);
  const metadataOff = { ...profile, include_metadata: false };
  const canonicalOff = { ...metadataOff, remove_gps: false };
  expect(
    parseExportPlan(
      { ...photoPlan, photo_render: canonicalOff },
      photoSource,
      photoPlan.roles,
      planID,
      { photo_render: metadataOff },
    ).photo_render,
  ).toEqual(canonicalOff);
  expect(() =>
    parseExportPlan(
      { ...photoPlan, photo_render: { ...profile, remove_gps: false } },
      photoSource,
      photoPlan.roles,
      planID,
      { photo_render: profile },
    ),
  ).toThrow();
  expect(() => validateExportOptions({ photo_render: { ...profile, quality: 0 } })).toThrow();
  expect(
    validateExportOptions({ photo_render: { ...profile, format: "png", quality: 90 } }).photo_render
      ?.quality,
  ).toBe(0);
  const { quality, ...pngProfile } = { ...profile, format: "png" };
  expect(validateExportOptions({ photo_render: pngProfile }).photo_render?.quality).toBe(0);
  // @ts-expect-error Runtime JSON can contain null.
  expect(() => validateExportOptions({ photo_render: { ...pngProfile, quality: null } })).toThrow();
  expect(() => validateExportOptions({ photo_render: { ...profile, long_edge: -1 } })).toThrow();
  const selection = {
    query: {
      filters: {},
      v: 1,
      syntax: "advanced",
      mode: "lexical",
      text: "",
      sort: { field: "name", direction: "asc" },
    },
    hidden: false,
    asset_ids: [id],
  };
  const fetcher = vi.spyOn(globalThis, "fetch").mockResolvedValue(Response.json(photoSource));
  expect(
    (await sealPhotoExportSource("session", selection, id, new AbortController().signal)).kind,
  ).toBe("photos");
  expect(JSON.parse(String(fetcher.mock.calls[0]![1]!.body))).toEqual({
    operation_id: id,
    kind: "photos",
    photos: selection,
  });
});

it("retries an ambiguous export failure once with the same request", async () => {
  const run = vi
    .fn()
    .mockRejectedValueOnce(new TypeError("Connection lost"))
    .mockResolvedValue("sealed");
  expect(await retryExportRequest(run, new AbortController().signal)).toBe("sealed");
  expect(run).toHaveBeenCalledTimes(2);
});

it.each([
  new APIError("Rate limited", 429, "rate_limit"),
  new APIError("Timed out", 503, "export_timeout"),
])("does not retry an export rejection: $message", async (error) => {
  const run = vi.fn().mockRejectedValue(error);
  await expect(retryExportRequest(run, new AbortController().signal)).rejects.toBe(error);
  expect(run).toHaveBeenCalledTimes(1);
});

it("does not retry an export after cancellation", async () => {
  const controller = new AbortController();
  const reason = new Error("Cancelled");
  const run = vi.fn().mockImplementation(() => {
    controller.abort(reason);
    return Promise.reject(new TypeError("Connection lost"));
  });
  await expect(retryExportRequest(run, controller.signal)).rejects.toBe(reason);
  expect(run).toHaveBeenCalledTimes(1);
});

it("stops after the second export server failure", async () => {
  const failure = new APIError("Unavailable", 503, "unavailable");
  const run = vi.fn().mockRejectedValue(failure);
  await expect(retryExportRequest(run, new AbortController().signal)).rejects.toBe(failure);
  expect(run).toHaveBeenCalledTimes(2);
});
