import { afterEach, beforeEach, expect, it, vi } from "vite-plus/test";
import { cleanup, fireEvent, render, screen } from "@testing-library/svelte";
import { planPDFReader, applyPDFReader } from "./generated/docbank.js";
import SettingsImageReader from "./SettingsImageReader.svelte";

const plansURL = "/api/v1/processing/image-reader/plans";
const setupURL = "/api/v1/processing/image-reader/setup";
const pdfPlansURL = "/api/v1/processing/image-reader/pdf/plans";
const pdfSetupURL = "/api/v1/processing/image-reader/pdf/setup";

const fingerprint = "a".repeat(64);
const reader = {
  fingerprint,
  manager: "Example",
  provider: "Provider",
  model: "synthetic-model",
  enabled: false,
};

const pdfReader = {
  ...reader,
  fingerprint: "c".repeat(64),
  scope:
    "Turning this on sends scanned pages among the first 20 of each PDF throughout this vault, including ones already here.",
};

type Reply = Record<string, unknown> | Response;
let replies: Reply[];
let calls: string[];
let setupBodies: Record<string, unknown>[];
let pdfSetupBodies: Record<string, unknown>[];
let pdfReplies: Reply[];

const respond = (reply: Reply) => (reply instanceof Response ? reply : Response.json(reply));

beforeEach(() => {
  replies = [];
  calls = [];
  setupBodies = [];
  pdfSetupBodies = [];
  pdfReplies = [{ ...reader, manager: "", provider: "", model: "" }];
  vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init) => {
    const url = typeof input === "string" ? input : input instanceof URL ? input.href : input.url;
    calls.push(url);
    if (url === setupURL) {
      setupBodies.push(JSON.parse(init?.body as string) as Record<string, unknown>);
      const { enabled: _enabled, ...applied } = reader;
      return respond(applied);
    }
    if (url === pdfSetupURL) {
      pdfSetupBodies.push(JSON.parse(init?.body as string) as Record<string, unknown>);
      const { enabled: _enabled, ...applied } = pdfReader;
      return respond(applied);
    }
    if (url === pdfPlansURL) {
      const next = pdfReplies.length > 1 ? pdfReplies.shift() : pdfReplies[0];
      if (!next) throw new Error("no pdf reply queued");
      return respond(next);
    }
    if (url !== plansURL) throw new Error(`unexpected ${url}`);
    const next = replies.length > 1 ? replies.shift() : replies[0];
    if (!next) throw new Error("no reply queued");
    return respond(next);
  });
});

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

function open(onauthfailure = vi.fn()) {
  render(SettingsImageReader, { session: "synthetic", onauthfailure });
  render(SettingsImageReader, {
    session: "synthetic",
    onauthfailure,
    title: "Scanned PDFs",
    planner: planPDFReader,
    applier: applyPDFReader,
    ownReader: true,
  });
  return onauthfailure;
}

it("names the source and what is sent, and Turn on posts the consent", async () => {
  replies = [reader];
  open();
  expect(await screen.findByText("Set in Example · Provider · synthetic-model")).toBeTruthy();
  expect(
    screen.getByText(
      (_, node) =>
        node?.tagName === "P" &&
        /sends photos already in your vault, and new ones, to Provider as 512-pixel copies/.test(
          (node.textContent ?? "").replace(/\s+/g, " "),
        ),
    ),
  ).toBeTruthy();
  await fireEvent.click(screen.getByRole("button", { name: "Turn on" }));
  expect(setupBodies).toEqual([{ plan_fingerprint: fingerprint, consent: true }]);
  expect(await screen.findByText("On")).toBeTruthy();
  expect(screen.queryByRole("button", { name: "Turn on" })).toBeNull();
});

it("without a managed reader, offers no Turn on", async () => {
  replies = [{ ...reader, manager: "", provider: "", model: "" }];
  open();
  expect(
    await screen.findByText(
      "No app-managed photo reader is available. If an app set one up, the Docbank log says why it isn't used.",
    ),
  ).toBeTruthy();
  expect(screen.queryByRole("button", { name: "Turn on" })).toBeNull();
});

it("retries a failed read", async () => {
  replies = [Response.json({ detail: "Daemon busy" }, { status: 500 })];
  open();
  expect((await screen.findByRole("alert")).textContent).toBe("Daemon busy");
  replies = [reader];
  await fireEvent.click(screen.getByRole("button", { name: "Try again" }));
  expect(await screen.findByRole("button", { name: "Turn on" })).toBeTruthy();
  expect(screen.queryByRole("alert")).toBeNull();
});

it("shows a failed Turn on and keeps the button", async () => {
  replies = [reader];
  open();
  const turnOn = await screen.findByRole("button", { name: "Turn on" });
  vi.mocked(fetch).mockImplementationOnce(async () =>
    Response.json({ detail: "Consent was refused." }, { status: 403 }),
  );
  await fireEvent.click(turnOn);
  expect((await screen.findByRole("alert")).textContent).toBe("Consent was refused.");
  expect(await screen.findByRole("button", { name: "Turn on" })).toBeTruthy();
});

it("reads the plan again when it changed under Turn on", async () => {
  replies = [reader];
  open();
  const turnOn = await screen.findByRole("button", { name: "Turn on" });
  replies = [{ ...reader, model: "newer-model", fingerprint: "b".repeat(64) }];
  vi.mocked(fetch).mockImplementationOnce(async () =>
    Response.json({ code: "processing_plan_changed", detail: "Changed." }, { status: 409 }),
  );
  await fireEvent.click(turnOn);
  expect(await screen.findByText("Set in Example · Provider · newer-model")).toBeTruthy();
  expect(screen.queryByRole("alert")).toBeNull();
});

it("shows a Scanned PDFs row that turns on separately from photos", async () => {
  replies = [reader];
  pdfReplies = [pdfReader];
  open();
  const [photoOn, pdfOn] = await screen.findAllByRole("button", { name: "Turn on" });
  expect(screen.getByText("Scanned PDFs")).toBeTruthy();
  expect(
    screen.getByText(
      (_, node) =>
        node?.tagName === "P" &&
        /sends scanned pages among the first 20 of each PDF throughout this vault, including ones already here. Pages go to Provider as images/.test(
          (node.textContent ?? "").replace(/\s+/g, " "),
        ),
    ),
  ).toBeTruthy();
  await fireEvent.click(pdfOn!);
  expect(pdfSetupBodies).toEqual([{ plan_fingerprint: pdfReader.fingerprint, consent: true }]);
  expect(setupBodies).toEqual([]);
  expect(await screen.findByText("On")).toBeTruthy();
  expect(photoOn!.isConnected).toBe(true);
  expect(screen.getAllByRole("button", { name: "Turn on" })).toHaveLength(1);
});

it("hides the Scanned PDFs row without a reader", async () => {
  replies = [reader];
  open();
  await screen.findByRole("button", { name: "Turn on" });
  expect(screen.queryByText("Scanned PDFs")).toBeNull();
});

it("shows a Scanned PDFs row for a reader the person set up", async () => {
  replies = [{ ...reader, manager: "" }];
  pdfReplies = [{ ...pdfReader, manager: "" }];
  open();
  expect(await screen.findByText("Scanned PDFs")).toBeTruthy();
  expect(await screen.findByRole("button", { name: "Turn on" })).toBeTruthy();
});

it("reads the Scanned PDFs plan again when it changed under Turn on", async () => {
  replies = [reader];
  pdfReplies = [pdfReader];
  open();
  const [, pdfOn] = await screen.findAllByRole("button", { name: "Turn on" });
  pdfReplies = [{ ...pdfReader, provider: "Other", fingerprint: "d".repeat(64) }];
  vi.mocked(fetch).mockImplementationOnce(async () =>
    Response.json({ code: "processing_plan_changed", detail: "Changed." }, { status: 409 }),
  );
  await fireEvent.click(pdfOn!);
  expect(
    await screen.findByText(
      (_, node) =>
        node?.tagName === "P" && /Pages go to Other as images/.test(node.textContent ?? ""),
    ),
  ).toBeTruthy();
  expect(screen.queryByRole("alert")).toBeNull();
});

it("shows a failed Scanned PDFs read with Try again", async () => {
  replies = [reader];
  pdfReplies = [Response.json({ detail: "PDF plan failed" }, { status: 500 })];
  open();
  expect((await screen.findByRole("alert")).textContent).toBe("PDF plan failed");
  pdfReplies = [pdfReader];
  const retry = screen.getByRole("button", { name: "Try again" });
  await fireEvent.click(retry);
  expect(await screen.findByText("Scanned PDFs")).toBeTruthy();
});
