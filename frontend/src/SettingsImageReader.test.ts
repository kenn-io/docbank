import { afterEach, beforeEach, expect, it, vi } from "vite-plus/test";
import { cleanup, fireEvent, render, screen } from "@testing-library/svelte";
import SettingsImageReader from "./SettingsImageReader.svelte";

const plansURL = "/api/v1/processing/image-reader/plans";
const setupURL = "/api/v1/processing/image-reader/setup";

const fingerprint = "a".repeat(64);
const reader = {
  fingerprint,
  manager: "Example",
  provider: "Provider",
  model: "synthetic-model",
  enabled: false,
};

type Reply = Record<string, unknown> | Response;
let replies: Reply[];
let calls: string[];
let setupBodies: Record<string, unknown>[];

const respond = (reply: Reply) => (reply instanceof Response ? reply : Response.json(reply));

beforeEach(() => {
  replies = [];
  calls = [];
  setupBodies = [];
  vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init) => {
    const url = typeof input === "string" ? input : input instanceof URL ? input.href : input.url;
    calls.push(url);
    if (url === setupURL) {
      setupBodies.push(JSON.parse(init?.body as string) as Record<string, unknown>);
      const { enabled: _enabled, ...applied } = reader;
      return respond(applied);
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
          node.textContent ?? "",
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
  expect(screen.getByRole("button", { name: "Turn on" })).toBeTruthy();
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
