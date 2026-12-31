import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/svelte";
import { afterEach, expect, it, vi } from "vite-plus/test";

const request = vi.hoisted(() => vi.fn());
vi.mock("./api-transport.js", () => ({ sessionResponse: request }));

import PromoNotice from "./PromoNotice.svelte";

const onreport = vi.fn();
const props = { session: "tab", onreport };

async function renderClaimed() {
  request.mockResolvedValue(
    Response.json({
      text: "Join the beta:",
      url: "https://example.com/?utm_source=app#beta",
    }),
  );
  render(PromoNotice, props);
  return screen.findByRole("link");
}

afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});

it("shows the claimed notice until it is dismissed", async () => {
  const link = await renderClaimed();
  expect(link.getAttribute("href")).toBe("https://example.com/?utm_source=app#beta");
  expect(link.textContent?.trim()).toBe("https://example.com/#beta");
  expect(onreport.mock.calls).toEqual([["beta_notice_shown"]]);

  await fireEvent.click(screen.getByRole("button", { name: "Dismiss" }));
  expect(screen.queryByRole("link")).toBeNull();
});

it.each([
  ["a click", new MouseEvent("click", { bubbles: true }), 1],
  ["a middle click", new MouseEvent("auxclick", { button: 1 }), 1],
  ["a right click", new MouseEvent("auxclick", { button: 2 }), 0],
])("counts %s correctly", async (_name, event, clicks) => {
  const link = await renderClaimed();
  link.dispatchEvent(event);
  expect(onreport.mock.calls.filter(([name]) => name === "beta_notice_clicked")).toHaveLength(
    clicks,
  );
});

it.each([
  ["it was already seen", () => Promise.resolve(new Response(null, { status: 204 }))],
  ["the reply has no link", () => Promise.resolve(Response.json({ text: "Join the beta:" }))],
  ["the request fails", () => Promise.reject(new TypeError("offline"))],
])("shows nothing when %s", async (_name, respond) => {
  request.mockImplementation(respond);
  render(PromoNotice, props);
  await waitFor(() => expect(request).toHaveBeenCalledOnce());
  await new Promise((resolve) => setTimeout(resolve, 0));
  expect(screen.queryByRole("link")).toBeNull();
  expect(onreport).not.toHaveBeenCalled();
});

it("waits for a background tab to become visible", async () => {
  const visibility = vi.spyOn(document, "visibilityState", "get").mockReturnValue("hidden");
  request.mockResolvedValue(
    Response.json({ text: "Join the beta:", url: "https://example.com/beta" }),
  );
  render(PromoNotice, props);
  expect(request).not.toHaveBeenCalled();

  visibility.mockReturnValue("visible");
  document.dispatchEvent(new Event("visibilitychange"));
  document.dispatchEvent(new Event("visibilitychange"));
  await screen.findByRole("link");
  expect(request).toHaveBeenCalledOnce();
  visibility.mockRestore();
});
