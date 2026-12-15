import { afterEach, describe, expect, it, vi } from "vite-plus/test";
import { cleanup, fireEvent, render, screen } from "@testing-library/svelte";
import EmailPDFButton from "./EmailPDFButton.svelte";
import { node, version } from "./version-test-fixtures.js";

const emailVersion = version("11111111-1111-4111-8111-111111111111", 1, "content_create", "a");
const receipt = {
  source: { version_id: emailVersion.id, sha256: emailVersion.blob_hash },
  attachment_id: "c".repeat(64),
  profile_fingerprint: "e".repeat(64),
  binding: { generation_id: "f".repeat(64), recipe: { paper: "Letter" } },
  output: { pdf_sha256: "6".repeat(64), pdf_size: 100, pages: 2 },
};

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

async function show(runtime: boolean, receipts: unknown[]) {
  const fetchMock = vi
    .spyOn(globalThis, "fetch")
    .mockImplementation(async (input) =>
      Response.json(input === "/api/v1/email-pdf/runtime" ? { configured: runtime } : receipts),
    );
  render(EmailPDFButton, {
    session: "short-lived",
    node,
    version: emailVersion,
    onauthfailure: vi.fn(),
  });
  await vi.waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(2));
  await new Promise((resolve) => setTimeout(resolve));
}

describe("email PDF panel", () => {
  it("stays hidden without a renderer or a saved PDF", async () => {
    await show(false, []);
    expect(screen.queryByRole("region", { name: "Exact email PDF" })).toBeNull();
  });

  it("offers every saved PDF and no rendering without a renderer", async () => {
    await show(false, [receipt]);
    expect(
      screen.getByRole("button", {
        name: "Download retained PDF · Letter · 2\u00a0pages\u00a0·\u00a0eeeeeeee",
      }),
    ).toBeTruthy();
    expect(screen.queryByRole("button", { name: /Render PDF/ })).toBeNull();
    expect(screen.queryByTitle("PDF paper")).toBeNull();
  });

  it("offers rendering where a renderer is configured", async () => {
    await show(true, []);
    expect(screen.getByRole("button", { name: "Render PDF with configured recipe" })).toBeTruthy();
    expect(screen.getByTitle("PDF paper")).toBeTruthy();
  });

  it("retries a failed configuration check without reopening", async () => {
    let checks = 0;
    vi.spyOn(globalThis, "fetch").mockImplementation(async (input) => {
      if (input !== "/api/v1/email-pdf/runtime") return Response.json([]);
      return ++checks === 1
        ? Response.json({ detail: "Temporarily unavailable" }, { status: 503 })
        : Response.json({ configured: true });
    });
    render(EmailPDFButton, {
      session: "short-lived",
      node,
      version: emailVersion,
      onauthfailure: vi.fn(),
    });
    await fireEvent.click(await screen.findByRole("button", { name: "Retry" }));
    expect(
      await screen.findByRole("button", { name: "Render PDF with configured recipe" }),
    ).toBeTruthy();
    expect(screen.queryByRole("button", { name: "Retry" })).toBeNull();
    expect(screen.queryByText("Temporarily unavailable")).toBeNull();
  });
});
