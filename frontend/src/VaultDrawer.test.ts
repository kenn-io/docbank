import { afterEach, expect, it, vi } from "vite-plus/test";
import { cleanup, fireEvent, render, screen, within } from "@testing-library/svelte";
import VaultDrawer from "./VaultDrawer.svelte";

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

function mockSystemRequests() {
  return vi.spyOn(globalThis, "fetch").mockImplementation(async (input) => {
    const url = String(input);
    if (url.includes("/storage"))
      return new Response(
        JSON.stringify({
          loose_blobs: 0,
          loose_bytes: 0,
          packs: 0,
          pack_stored_bytes: 0,
          packed_blobs: 0,
          packed_raw_bytes: 0,
          packed_stored_bytes: 0,
          dead_packed_bytes: 0,
          stores: [],
        }),
      );
    if (url.includes("/backup/"))
      return new Response(
        JSON.stringify({ repository: { id: "demo", path: "/demo/backups" }, items: [] }),
      );
    if (url.includes("/jobs")) return new Response(JSON.stringify({ items: [], lanes: [] }));
    throw new Error(`Unexpected request ${url}`);
  });
}

it("lists the sections in order and opens on disk use", async () => {
  mockSystemRequests();
  render(VaultDrawer, {
    session: "synthetic",
    onclose: vi.fn(),
    onauthfailure: vi.fn(),
  });
  const drawer = screen.getByRole("dialog", { name: "System" });
  expect(
    within(drawer)
      .getAllByRole("tab")
      .map((tab) => tab.textContent?.trim()),
  ).toEqual(["Disk use", "Running now", "Backups"]);
  expect(within(drawer).getByRole("tab", { name: "Disk use", selected: true })).toBeTruthy();
  expect(await within(drawer).findByText("Total on disk")).toBeTruthy();
});

it("links Search by meaning and Protected folders to their Settings sections", () => {
  mockSystemRequests();
  render(VaultDrawer, {
    session: "synthetic",
    onclose: vi.fn(),
    onauthfailure: vi.fn(),
  });
  const links = within(screen.getByRole("navigation", { name: "Settings" })).getAllByRole("link");
  expect(links.map((link) => [link.textContent, link.getAttribute("href")])).toEqual([
    ["Search by meaning", "/settings#search-by-meaning"],
    ["Protected folders", "/settings#protected-folders"],
  ]);
});

it("keeps navigation and close inside the active tool's dialog", async () => {
  mockSystemRequests();
  const onclose = vi.fn();
  render(VaultDrawer, { session: "synthetic", onclose, onauthfailure: vi.fn() });
  await fireEvent.click(screen.getByRole("tab", { name: "Backups" }));
  const drawer = screen.getByRole("dialog", { name: "System" });
  expect(within(drawer).getByRole("link", { name: "Search by meaning" })).toBeTruthy();
  await fireEvent.click(within(drawer).getByRole("tab", { name: "Running now" }));
  const activityTab = await screen.findByRole("tab", { name: "Running now", selected: true });
  const activity = screen.getByRole("dialog", { name: "System" });
  expect(activity.contains(activityTab)).toBe(true);
  expect(within(activity).getAllByRole("button", { name: /^Close/, hidden: true })).toHaveLength(1);
  expect(
    within(activity)
      .getAllByRole("heading")
      .map((heading) => heading.textContent),
  ).toEqual(["System"]);
  await fireEvent.click(within(activity).getByRole("tab", { name: "Disk use" }));
  expect(screen.getAllByRole("dialog")).toHaveLength(1);
  await fireEvent.click(screen.getByRole("button", { name: "Close System" }));
  expect(onclose).toHaveBeenCalledOnce();
});

it("keeps keyboard focus on the selected tab when switching drawer contents", async () => {
  mockSystemRequests();
  render(VaultDrawer, {
    session: "synthetic",
    onclose: vi.fn(),
    onauthfailure: vi.fn(),
  });
  const disk = screen.getByRole("tab", { name: "Disk use" });
  disk.focus();
  await fireEvent.keyDown(disk, { key: "ArrowRight" });
  const jobs = screen.getByRole("tab", { name: "Running now", selected: true });
  await vi.waitFor(() => expect(document.activeElement).toBe(jobs));
  await fireEvent.keyDown(jobs, { key: "ArrowRight" });
  const backups = screen.getByRole("tab", { name: "Backups", selected: true });
  await vi.waitFor(() => expect(document.activeElement).toBe(backups));
  await fireEvent.keyDown(backups, { key: "ArrowRight" });
  const wrapped = screen.getByRole("tab", { name: "Disk use", selected: true });
  await vi.waitFor(() => expect(document.activeElement).toBe(wrapped));
});
