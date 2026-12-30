import { readFileSync } from "node:fs";
import { afterEach, expect, it, vi } from "vite-plus/test";
import type { BatesExport, RedactionMask, RedactionPreparation } from "./generated/docbank.js";
import type { NumberingInputs } from "./redactionNumbering.js";
import { pageDigest } from "./pages.js";
import {
  decodeRecipientPackage,
  formatRecipientCoverSheet,
  isNumberedRedactionExport,
  parseSavedRecipientReviewFiles,
  recipientText,
  validateRecipientPackageBatch,
} from "./redactionRecipientPackage.js";
import { RecipientPackageController } from "./recipientPackageController.svelte.js";
import { mutationsInFlight } from "./api-transport.js";

const allocation = "11111111-1111-4111-8111-111111111111";
const namespace = "22222222-2222-4222-8222-222222222222";
const inputs = {
  preparation: {},
  masks: [],
  review: {
    sha256: "a".repeat(64),
    resolved: {
      page_count: 2,
      runs: [
        { page: 1, text: "[REDACTED] " },
        { page: 1, text: "café" },
      ],
    },
  },
} as unknown as NumberingInputs;
const text = {
  size: 18,
  sha256: "9c6c0c72a0d9c40bc29138ca3fb086b361cdff82d7f7b32f22be6050aa96e797",
};
const artifact = {
  allocation_id: allocation,
  namespace: { namespace_id: namespace },
  page_count: 2,
  pages: [{ label: "CASE000001" }, { label: "CASE000002" }],
  manifest_sha256: "b".repeat(64),
  recipe_sha256: "c".repeat(64),
  blob_sha256: "d".repeat(64),
  size: 100,
} as BatesExport;
function response() {
  const file = (path: string) => ({ path, size: 10, sha256: "f".repeat(64) });
  const profile = { encoding: "utf-8", date_format: "", declared_timezone: "" };
  return {
    contract: "native-pdf-recipient-download/v1",
    id: "e".repeat(48),
    expires_at: "2026-01-01T00:02:00Z",
    name: "recipient.zip",
    verification: "masks_text_and_numbers",
    url: "/api/daemon/web-download/file?ticket=" + "A".repeat(43),
    size: 1234,
    sha256: "e".repeat(64),
    receipt: {
      contract: "native-pdf-recipient-package/v1",
      document_count: 1,
      page_count: 2,
      dat_profile: {
        ...profile,
        id: "dat-concordance-v1",
        field: 20,
        qualifier: 254,
        newline_in_field: 174,
        header_row: true,
        columns: ["DOCID", "LABELSET", "BEGBATES", "ENDBATES", "PDF", "TEXT", "PAGECOUNT"],
      },
      opt_profile: {
        ...profile,
        id: "opt-standard-v1",
        field: 44,
        qualifier: 0,
        newline_in_field: 0,
        header_row: false,
        columns: [
          "ImageKey",
          "VolumeName",
          "ImagePath",
          "DocumentBreak",
          "FolderBreak",
          "BoxBreak",
          "PageCount",
        ],
      },
      load_file: file("VOL001/DATA.DAT"),
      page_map: file("VOL001/DATA.OPT"),
      mapping: file("mapping.json"),
      documents: [
        {
          ordinal: 1,
          document_id: "CASE000001",
          allocation_id: allocation,
          namespace_id: namespace,
          artifact_manifest_sha256: "b".repeat(64),
          recipe_sha256: "c".repeat(64),
          review_sha256: "a".repeat(64),
          page_count: 2,
          labels: ["CASE000001", "CASE000002"],
          pdf: { path: "VOL001/PDF/000001.pdf", size: 100, sha256: "d".repeat(64) },
          text: { path: "VOL001/TEXT/000001.txt", ...text },
        },
      ],
    },
  };
}
afterEach(() => vi.restoreAllMocks());
it("pins label-free UTF-8 text, including empty pages, independently of the returned receipt", () => {
  expect(recipientText(inputs)).toEqual(text);
  expect(
    decodeRecipientPackage(response(), [{ inputs, artifact }]).receipt.documents[0]!.text,
  ).toEqual({
    path: "VOL001/TEXT/000001.txt",
    ...text,
  });
  for (const change of [
    (r: ReturnType<typeof response>) => {
      r.receipt.documents[0]!.text.sha256 = "0".repeat(64);
    },
    (r: ReturnType<typeof response>) => {
      r.receipt.documents[0]!.pdf.sha256 = "0".repeat(64);
    },
    (r: ReturnType<typeof response>) => {
      r.receipt.documents[0]!.review_sha256 = "0".repeat(64);
    },
    (r: ReturnType<typeof response>) => {
      r.receipt.documents[0]!.allocation_id = namespace;
    },
    (r: ReturnType<typeof response>) => {
      r.receipt.documents[0]!.labels = ["CASE000003", "CASE000004"];
      r.receipt.documents[0]!.document_id = "CASE000003";
    },
    (r: ReturnType<typeof response>) => {
      r.receipt.dat_profile.columns.reverse();
    },
    (r: ReturnType<typeof response>) => {
      r.receipt.page_count = 3;
      r.receipt.documents[0]!.page_count = 3;
    },
    (r: ReturnType<typeof response>) => {
      r.verification = "recorded_bytes_and_numbers";
    },
    (r: ReturnType<typeof response>) => {
      r.url = "https://example.org" + r.url;
    },
    (r: ReturnType<typeof response>) => {
      r.url += "&ticket=" + "B".repeat(43);
    },
    (r: ReturnType<typeof response>) => {
      r.receipt.mapping.path = "../mapping.json";
    },
  ]) {
    const r = response();
    change(r);
    expect(() => decodeRecipientPackage(r, [{ inputs, artifact }])).toThrow();
  }
});

it("offers a native ticket download bound to the completed delivery without counting the build as a vault write", async () => {
  const click = vi.spyOn(HTMLAnchorElement.prototype, "click").mockImplementation(function (
    this: HTMLAnchorElement,
  ) {
    expect(this.getAttribute("href")).toBe(response().url);
    expect(this.download).toBe("recipient.zip");
  });
  const fetch = vi.spyOn(globalThis, "fetch").mockImplementation(async (_url, options) => {
    expect(mutationsInFlight()).toBe(0);
    expect(JSON.parse(options!.body as string)).toEqual({
      documents: [
        {
          allocation_id: allocation,
          preparation: {},
          masks: [],
          review_sha256: "a".repeat(64),
        },
      ],
    });
    return new Response(JSON.stringify(response()));
  });
  const controller = new RecipientPackageController(() => "tab", vi.fn());
  await controller.start(inputs, artifact);
  expect(fetch).toHaveBeenCalledTimes(1);
  expect(click).toHaveBeenCalledTimes(1);
  expect(controller.phase).toBe("idle");
  expect(controller.message).toBe("Download started. Keep this review open until it finishes.");
  fetch.mockResolvedValueOnce(new Response(null, { status: 204 }));
  await controller.stop();
});

it("keeps retries blocked after a lost creation reply until fresh owner cleanup succeeds", async () => {
  const fetch = vi
    .spyOn(globalThis, "fetch")
    .mockRejectedValueOnce(new TypeError("Lost reply"))
    .mockResolvedValueOnce(
      new Response(JSON.stringify({ detail: "Removal failed" }), { status: 500 }),
    );
  const controller = new RecipientPackageController(() => "tab", vi.fn());
  await controller.start(inputs, artifact);
  expect(controller.phase).toBe("cleanup-failed");
  expect(controller.error).toBe(
    "The recipient ZIP could not be released. Release it before trying again.",
  );
  await controller.start(inputs, artifact);
  expect(fetch).toHaveBeenCalledTimes(2);
  expect(fetch.mock.calls[1]![1]!.method).toBe("DELETE");
  expect(fetch.mock.calls[1]![1]!.signal?.aborted).toBe(false);
  fetch.mockResolvedValueOnce(new Response(null, { status: 204 }));
  await controller.release();
  expect(controller.phase).toBe("idle");
  const click = vi.spyOn(HTMLAnchorElement.prototype, "click").mockImplementation(() => {});
  fetch.mockResolvedValueOnce(new Response(JSON.stringify(response())));
  await controller.start(inputs, artifact);
  expect(click).toHaveBeenCalledTimes(1);
  fetch.mockResolvedValueOnce(new Response(null, { status: 204 }));
  await controller.stop();
});

it("serializes cancellation cleanup across deliveries and ignores a late successful reply", async () => {
  let created!: (r: Response) => void, released!: (r: Response) => void;
  const fetch = vi
    .spyOn(globalThis, "fetch")
    .mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          created = resolve;
        }),
    )
    .mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          released = resolve;
        }),
    );
  const click = vi.spyOn(HTMLAnchorElement.prototype, "click").mockImplementation(() => {});
  const controller = new RecipientPackageController(() => "tab", vi.fn());
  const build = controller.start(inputs, artifact);
  const cleanup = controller.cancel();
  expect(controller.phase).toBe("releasing");
  expect(fetch.mock.calls[0]![1]!.signal?.aborted).toBe(true);
  expect(fetch.mock.calls[1]![1]!.signal?.aborted).toBe(false);
  await controller.start(inputs, { ...artifact, allocation_id: namespace });
  expect(fetch).toHaveBeenCalledTimes(2);
  created(new Response(JSON.stringify(response())));
  await build;
  expect(click).not.toHaveBeenCalled();
  released(new Response(null, { status: 204 }));
  await cleanup;
  expect(controller.phase).toBe("idle");
});

it("does not cancel an existing transfer when another package reports busy", async () => {
  const fetch = vi
    .spyOn(globalThis, "fetch")
    .mockResolvedValueOnce(
      new Response(
        JSON.stringify({ code: "recipient_package_busy", detail: "Another package is active" }),
        { status: 503 },
      ),
    );
  const controller = new RecipientPackageController(() => "tab", vi.fn());
  await controller.start(inputs, artifact);
  expect(controller.phase).toBe("idle");
  expect(controller.error).toBe(
    "Another recipient ZIP is being prepared or downloaded. Try again when it finishes.",
  );
  expect(fetch).toHaveBeenCalledTimes(1);
});

it("keeps one download status line without hiding a package that is still building", async () => {
  let created!: (r: Response) => void;
  vi.spyOn(globalThis, "fetch").mockImplementationOnce(
    () =>
      new Promise((resolve) => {
        created = resolve;
      }),
  );
  const controller = new RecipientPackageController(() => "tab", vi.fn());
  expect(controller.note("first", "PDF started")).toBe(true);
  expect([controller.allocation, controller.message]).toEqual(["first", "PDF started"]);
  const build = controller.start(inputs, artifact);
  expect(controller.note("first", "PDF started")).toBe(false);
  expect(controller.allocation).toBe(artifact.allocation_id);
  created(new Response(JSON.stringify({ code: "recipient_package_busy" }), { status: 503 }));
  await build;
  expect(controller.note("first", "PDF started")).toBe(true);
  expect(controller.error).toBe("");
});

it("keeps a failed release recoverable after the review that owned it closes", async () => {
  const click = vi.spyOn(HTMLAnchorElement.prototype, "click").mockImplementation(() => {});
  const fetch = vi
    .spyOn(globalThis, "fetch")
    .mockResolvedValueOnce(new Response(JSON.stringify(response())))
    .mockResolvedValueOnce(new Response(JSON.stringify({ detail: "Busy disk" }), { status: 500 }));
  const controller = new RecipientPackageController(() => "tab", vi.fn());
  await controller.start(inputs, artifact);
  expect(click).toHaveBeenCalledOnce();
  await controller.stop();
  // No delivery owns the failure now, so the review panel shows the release action.
  expect([controller.phase, controller.allocation]).toEqual(["cleanup-failed", ""]);
  expect(controller.error).toBe(
    "The recipient ZIP could not be released. Release it before trying again.",
  );
  fetch.mockResolvedValueOnce(new Response(null, { status: 204 }));
  await controller.release();
  expect([controller.phase, controller.error]).toEqual(["idle", ""]);
  expect(fetch.mock.calls.at(-1)![1]!.method).toBe("DELETE");
});

function buildSavedReviewFixture() {
  const prep = JSON.parse(
    readFileSync("../cmd/docbank/testdata/redaction-preparation.json", "utf8"),
  ) as RedactionPreparation;
  const masks: RedactionMask[] = [
    {
      id: "33333333-3333-4333-8333-333333333333",
      selector: { kind: "page", map_sha256: prep.map.sha256, pages: [1] },
    },
  ];
  const selection = { node_id: prep.selection.node_id, source: prep.selection.source };
  const preparationSHA = pageDigest({ ...prep, selection });
  const decisionsSHA = pageDigest(
    masks.map((m) => ({
      id: m.id,
      member_id: selection.source.version_id,
      action: "redact",
      reason: "",
      label: "",
      uncertain: false,
      selector: m.selector,
    })),
  );
  const recipe = {
    contract: "raster-redaction/v1",
    dpi: 300,
    font_sha256: "1".repeat(64),
    max_axis: 4000,
    max_pixels: 12_000_000,
    max_staging_bytes: 512 << 20,
    padding_pixels: 2,
    page_timeout_seconds: 60,
    qualified_peak_rss_bytes: 1 << 30,
    renderer_sha256: "2".repeat(64),
    wasm_memory_bytes: 512 << 20,
    writer_version: "v3",
  };
  const resolvedBase = {
    contract: "redaction-plan/v1",
    map_sha256: prep.map.sha256,
    recipe_sha256: pageDigest(recipe),
    page_count: 1,
    pages: prep.map.pages,
    gaps: prep.map.gaps,
    redact_boxes: [],
    removed: [],
    runs: [{ page: 1, text: "[REDACTED]" }],
    uncertain_decision_ids: [],
    regions: [],
  };
  const resolved = { ...resolvedBase, sha256: pageDigest(resolvedBase) };
  const reviewIdentity = {
    contract: "native-pdf-redaction-review/v1",
    selection,
    preparation_sha256: preparationSHA,
    decisions_sha256: decisionsSHA,
    recipe,
    resolved,
  };
  const review = {
    ...reviewIdentity,
    observed_node_revision: prep.selection.revision,
    sha256: pageDigest(reviewIdentity),
  };
  const numberedArtifact = {
    ...artifact,
    state: "verified",
    page_count: 1,
    pages: [{ label: "CASE000001" }],
    recipe: {
      contract: "native-pdf-numbered/v1",
      preparation_sha256: preparationSHA,
      decisions_sha256: decisionsSHA,
      review_sha256: review.sha256,
      resolved_sha256: resolved.sha256,
      page_count: 1,
    },
  } as BatesExport;
  const encode = (value: unknown) => new TextEncoder().encode(JSON.stringify(value));
  return {
    prep,
    masks,
    review,
    numberedArtifact,
    files: {
      preparation: encode(prep),
      masks: encode(masks),
      review: encode(review),
    },
  };
}

it("validates saved private review files against a retained numbered redaction and refuses mismatches", () => {
  const { prep, masks, review, numberedArtifact, files } = buildSavedReviewFixture();
  expect(isNumberedRedactionExport(numberedArtifact)).toBe(true);
  expect(
    isNumberedRedactionExport({
      ...numberedArtifact,
      recipe: { contract: "bates-stamp/v1" },
    }),
  ).toBe(false);
  expect(isNumberedRedactionExport({ ...numberedArtifact, namespace: undefined })).toBe(false);

  const parsed = parseSavedRecipientReviewFiles(files, numberedArtifact);
  expect(parsed.preparation).toEqual(prep);
  expect(parsed.masks).toEqual(masks);
  expect(parsed.review).toEqual(review);

  expect(() =>
    parseSavedRecipientReviewFiles(files, {
      ...numberedArtifact,
      recipe: { contract: "bates-stamp/v1" },
    }),
  ).toThrow("completed numbered redactions");

  expect(() =>
    parseSavedRecipientReviewFiles(files, {
      ...numberedArtifact,
      recipe: {
        ...(numberedArtifact.recipe as Record<string, unknown>),
        preparation_sha256: "0".repeat(64),
      },
    }),
  ).toThrow("Preparation file does not match this kept PDF");

  expect(() =>
    parseSavedRecipientReviewFiles(
      { preparation: files.review, masks: files.masks, review: files.review },
      numberedArtifact,
    ),
  ).toThrow("Preparation file is not a valid Docbank preparation");

  expect(() =>
    parseSavedRecipientReviewFiles(files, {
      ...numberedArtifact,
      recipe: {
        ...(numberedArtifact.recipe as Record<string, unknown>),
        review_sha256: "0".repeat(64),
      },
    }),
  ).toThrow("Review files do not match this kept PDF");

  const otherMasks = new TextEncoder().encode(
    JSON.stringify([
      {
        id: "44444444-4444-4444-8444-444444444444",
        selector: { kind: "page", map_sha256: prep.map.sha256, pages: [1] },
      },
    ]),
  );
  expect(() =>
    parseSavedRecipientReviewFiles(
      { preparation: files.preparation, masks: otherMasks, review: files.review },
      numberedArtifact,
    ),
  ).toThrow("Review file does not match the preparation and masks files");
});

it("keeps failed cleanup recoverable when the owning controls unmount during building or releasing", async () => {
  let finishDelete!: (res: Response) => void;
  let deletes = 0;
  const fetcher = vi.spyOn(globalThis, "fetch").mockImplementation((_url, init) => {
    if (init?.method === "DELETE") {
      deletes++;
      if (deletes === 1)
        return new Promise<Response>((resolve) => {
          finishDelete = resolve;
        });
      return Promise.resolve(new Response(null, { status: 204 }));
    }
    return new Promise<Response>((_resolve, reject) => {
      const signal = init?.signal as AbortSignal | undefined;
      signal?.addEventListener("abort", () => reject(signal.reason), { once: true });
    });
  });

  const controller = new RecipientPackageController(() => "tab", vi.fn());
  const build = controller.start(inputs, artifact);
  expect(controller.phase).toBe("building");
  const releasePromise = controller.cancel();
  expect(controller.phase).toBe("releasing");
  // Unmounting during releasing clears allocation without issuing a second DELETE.
  controller.detach(allocation);
  expect(controller.allocation).toBe("");
  expect(deletes).toBe(1);
  finishDelete(new Response(JSON.stringify({ detail: "Busy disk" }), { status: 500 }));
  await Promise.all([build, releasePromise]);
  expect([controller.phase, controller.allocation]).toEqual(["cleanup-failed", ""]);
  await controller.release();
  expect(controller.phase).toBe("idle");
  expect(deletes).toBe(2);

  // Detaching directly during building cancels once and surfaces cleanup failure at drawer level.
  deletes = 0;
  fetcher.mockImplementation((_url, init) => {
    if (init?.method === "DELETE") {
      deletes++;
      return Promise.resolve(
        new Response(JSON.stringify({ detail: "Busy disk" }), { status: 500 }),
      );
    }
    return new Promise<Response>((_resolve, reject) => {
      const signal = init?.signal as AbortSignal | undefined;
      signal?.addEventListener("abort", () => reject(signal.reason), { once: true });
    });
  });
  const secondBuild = controller.start(inputs, artifact);
  controller.detach(allocation);
  await secondBuild;
  await vi.waitFor(() => expect(controller.phase).toBe("cleanup-failed"));
  expect(controller.allocation).toBe("");
  expect(deletes).toBe(1);
});

it("validates multi-document batch limits before uploading and verifies ordered multi-document receipts", async () => {
  const secondAlloc = "33333333-3333-4333-8333-333333333333";
  const secondInputs = {
    preparation: {},
    masks: [],
    review: {
      sha256: "9".repeat(64),
      resolved: {
        page_count: 1,
        runs: [{ page: 1, text: "KEEP" }],
      },
    },
  } as unknown as NumberingInputs;
  const secondText = recipientText(secondInputs);
  const secondArtifact = {
    allocation_id: secondAlloc,
    namespace: { namespace_id: namespace },
    page_count: 1,
    pages: [{ label: "CASE000010" }],
    manifest_sha256: "7".repeat(64),
    recipe_sha256: "8".repeat(64),
    blob_sha256: "6".repeat(64),
    size: 200,
  } as BatesExport;

  expect(() => validateRecipientPackageBatch([])).toThrow("at least one");
  expect(() =>
    validateRecipientPackageBatch([
      { inputs, artifact },
      { inputs, artifact },
    ]),
  ).toThrow("appear only once");
  expect(() =>
    validateRecipientPackageBatch([
      { inputs, artifact },
      {
        inputs: secondInputs,
        artifact: { ...secondArtifact, pages: [{ label: "CASE000001" }] } as BatesExport,
      },
    ]),
  ).toThrow("Duplicate Bates label");
  expect(() =>
    validateRecipientPackageBatch([
      {
        inputs: secondInputs,
        artifact: { ...secondArtifact, pages: [{ label: "CASE,000010" }] } as BatesExport,
      },
    ]),
  ).toThrow("cannot be imported");
  const overLimit = Array.from({ length: 17 }, (_, i) => ({
    inputs: secondInputs,
    artifact: {
      ...secondArtifact,
      allocation_id: `33333333-3333-4333-8333-${String(i + 1).padStart(12, "0")}`,
      pages: [{ label: `CASE${String(i + 100).padStart(6, "0")}` }],
    } as BatesExport,
  }));
  expect(() => validateRecipientPackageBatch(overLimit)).toThrow("at most 16 documents");
  const overPages = Array.from({ length: 5 }, (_, i) => ({
    inputs: {
      ...secondInputs,
      review: {
        ...secondInputs.review,
        resolved: { page_count: 13, runs: [{ page: 1, text: "KEEP" }] },
      },
    } as unknown as NumberingInputs,
    artifact: {
      ...secondArtifact,
      allocation_id: `44444444-4444-4444-8444-${String(i + 1).padStart(12, "0")}`,
      page_count: 13,
      pages: Array.from({ length: 13 }, (_, p) => ({ label: `PAGE-${i}-${p}` })),
    } as BatesExport,
  }));
  expect(() => validateRecipientPackageBatch(overPages)).toThrow("at most 64 pages");

  // Local batch validation failure in controller must not call POST or DELETE.
  const fetcher = vi.spyOn(globalThis, "fetch");
  const controller = new RecipientPackageController(() => "tab", vi.fn());
  await controller.startBatch([
    { inputs, artifact },
    { inputs, artifact },
  ]);
  expect(fetcher).not.toHaveBeenCalled();
  expect(controller.phase).toBe("idle");
  expect(controller.error).toContain("appear only once");

  const batchResp = response();
  batchResp.receipt.document_count = 2;
  batchResp.receipt.page_count = 3;
  batchResp.receipt.documents = [
    {
      ordinal: 1,
      document_id: "CASE000010",
      allocation_id: secondAlloc,
      namespace_id: namespace,
      artifact_manifest_sha256: "7".repeat(64),
      recipe_sha256: "8".repeat(64),
      review_sha256: "9".repeat(64),
      page_count: 1,
      labels: ["CASE000010"],
      pdf: { path: "VOL001/PDF/000001.pdf", size: 200, sha256: "6".repeat(64) },
      text: { path: "VOL001/TEXT/000001.txt", ...secondText },
    },
    {
      ordinal: 2,
      document_id: "CASE000001",
      allocation_id: allocation,
      namespace_id: namespace,
      artifact_manifest_sha256: "b".repeat(64),
      recipe_sha256: "c".repeat(64),
      review_sha256: "a".repeat(64),
      page_count: 2,
      labels: ["CASE000001", "CASE000002"],
      pdf: { path: "VOL001/PDF/000002.pdf", size: 100, sha256: "d".repeat(64) },
      text: { path: "VOL001/TEXT/000002.txt", ...text },
    },
  ];
  const ordered = [
    { inputs: secondInputs, artifact: secondArtifact },
    { inputs, artifact },
  ];
  expect(decodeRecipientPackage(batchResp, ordered).receipt.document_count).toBe(2);
  // Swapped order in receipt must be rejected.
  expect(() =>
    decodeRecipientPackage(batchResp, [
      { inputs, artifact },
      { inputs: secondInputs, artifact: secondArtifact },
    ]),
  ).toThrow();
  // Tampered second document hash must be rejected.
  const tampered = structuredClone(batchResp);
  tampered.receipt.documents[1]!.pdf.sha256 = "0".repeat(64);
  expect(() => decodeRecipientPackage(tampered, ordered)).toThrow();
});

it("formats deterministic Markdown cover sheets with escaped labels and manages controller lifecycle", async () => {
  const pkg = response();
  pkg.receipt.documents[0]!.document_id = "CASE|0001";
  pkg.receipt.documents[0]!.labels = ["CASE|0001", "CASE`0002"];
  const md = formatRecipientCoverSheet(pkg);
  expect(md).toContain("- **Archive:** `recipient.zip`\n");
  expect(md).toContain(`- **Archive SHA-256:** \`${pkg.sha256}\`\n`);
  expect(md).toContain(`- **Receipt SHA-256:** \`${pageDigest(pkg.receipt)}\`\n`);
  expect(md).toContain(
    `| 1 | \`CASE\\|0001\` | \`CASE\\|0001\` | \`\`CASE\`0002\`\` | 2 | \`VOL001/PDF/000001.pdf\` |`,
  );
  expect(md).toContain("Unmasked image content and producer identity are not proven.");

  const saved: { href: string; download: string }[] = [];
  let blobText = "";
  vi.spyOn(URL, "createObjectURL").mockImplementation((blob) => {
    void (blob as Blob).text().then((t) => {
      blobText = t;
    });
    return "blob:cover-sheet";
  });
  vi.spyOn(URL, "revokeObjectURL").mockImplementation(() => {});
  vi.spyOn(HTMLAnchorElement.prototype, "click").mockImplementation(function (
    this: HTMLAnchorElement,
  ) {
    saved.push({ href: this.getAttribute("href") ?? "", download: this.download });
  });
  const fetch = vi
    .spyOn(globalThis, "fetch")
    .mockResolvedValueOnce(new Response(JSON.stringify(response())));

  const controller = new RecipientPackageController(() => "tab", vi.fn());
  await controller.start(inputs, artifact);
  expect(controller.coverSheet?.name).toBe("recipient-cover-sheet.md");
  controller.saveCoverSheet();
  expect(saved).toHaveLength(2);
  expect(saved[1]).toEqual({ href: "blob:cover-sheet", download: "recipient-cover-sheet.md" });
  await vi.waitFor(() => expect(blobText).toContain("# Delivery Cover Sheet"));
  expect(blobText).toContain("CASE000001");

  // Changing inputs or noting another download clears the cover sheet.
  controller.clearCoverSheet(artifact.allocation_id);
  expect(controller.coverSheet).toBeNull();
  fetch.mockResolvedValueOnce(new Response(null, { status: 204 }));
  await controller.stop();
});
