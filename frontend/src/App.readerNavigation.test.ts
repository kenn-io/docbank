import { afterEach, beforeEach, expect, it, vi } from "vite-plus/test";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/svelte";
import App from "./App.svelte";
import { node as fileNode, root } from "./version-test-fixtures.js";

const listedFile = {
  ...fileNode,
  kind: "file" as const,
  current_version_id: "22222222-2222-4222-8222-222222222222",
  revision: 1001,
};
const credentials = "web_session=synthetic&web_upload_secret=proof&";

beforeEach(() => {
  vi.stubGlobal(
    "ResizeObserver",
    class {
      observe() {}
      unobserve() {}
      disconnect() {}
    },
  );
});
afterEach(() => {
  cleanup();
  history.replaceState(null, "", "/");
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

function api(override: (url: string) => Response | Promise<Response> | undefined) {
  return vi.spyOn(globalThis, "fetch").mockImplementation(async (input) => {
    const url = typeof input === "string" ? input : input instanceof URL ? input.href : input.url;
    if (url === "/api/v1/path?path=%2F") return Response.json(root);
    if (url === "/api/daemon/web-auth") return Response.json({ enabled: true });
    if (url === "/api/v1/pages/runtime") return Response.json({ runtime_available: true });
    return override(url) ?? Response.json({ items: [], total: 0, limit: 1000, offset: 0 });
  });
}

it.each([false, true])(
  "steps through readable files in the live folder, replaced head=%s",
  async (replaced) => {
    history.replaceState(null, "", `/#${credentials}`);
    const name = replaced ? "z.pdf" : "z.md";
    const items = [
      { ...listedFile, id: 10, name: "a.pdf", path: "/a.pdf", mime_type: "application/pdf" },
      { ...listedFile, id: 11, name: "photo.png", path: "/photo.png", mime_type: "image/png" },
      {
        ...listedFile,
        id: 12,
        name,
        path: `/${name}`,
        mime_type: replaced ? "application/pdf" : "text/markdown",
      },
    ];
    const fetched = api((url) => {
      if (url.includes("/children"))
        return Response.json({
          directory: root,
          items,
          total: items.length,
          limit: 1000,
          offset: 0,
        });
      const item = items.find(({ id }) => url === `/api/v1/nodes/${id}`);
      if (replaced && item?.id === 12)
        return Response.json({
          ...item,
          current_version_id: "11111111-1111-4111-8111-111111111111",
          revision: item.revision + 1,
        });
      return item && Response.json(item);
    });
    render(App);
    await fireEvent.click(await screen.findByRole("cell", { name: "a.pdf" }));
    await fireEvent.click(await screen.findByRole("button", { name: "Open" }));
    const dialog = await screen.findByRole("dialog", { name: "Read a.pdf" });
    const nav = within(within(dialog).getByRole("navigation", { name: "Reader navigation" }));
    expect((nav.getByRole("button", { name: "Previous" }) as HTMLButtonElement).disabled).toBe(
      true,
    );
    await fireEvent.click(nav.getByRole("button", { name: "Next" }));
    expect(await screen.findByRole("dialog", { name: `Read ${name}` })).toBe(dialog);
    expect(nav.getByText("Document 3 of 3")).toBeTruthy();
    expect((nav.getByRole("button", { name: "Next" }) as HTMLButtonElement).disabled).toBe(true);
    expect(fetched).toHaveBeenCalledWith("/api/v1/nodes/12", expect.any(Object));
    if (replaced) {
      const request = fetched.mock.calls.findLast(
        ([input]) => input === "/api/daemon/web-download",
      );
      const body = request?.[1]?.body;
      expect(typeof body === "string" ? (JSON.parse(body) as unknown) : undefined).toMatchObject({
        node_id: 12,
        revision: 1002,
      });
    }
    await fireEvent.click(within(dialog).getByRole("button", { name: "Close" }));
    expect(document.activeElement).toBe(screen.getByRole("cell", { name }).closest("tr"));
  },
);

it("disables Redact PDF while a reader step is pending", async () => {
  history.replaceState(null, "", `/#${credentials}`);
  const items = [
    { ...listedFile, id: 10, name: "a.pdf", path: "/a.pdf", mime_type: "application/pdf" },
    { ...listedFile, id: 12, name: "b.pdf", path: "/b.pdf", mime_type: "application/pdf" },
  ];
  let release = () => {};
  const held = new Promise<void>((resolve) => (release = resolve));
  api((url) => {
    if (url.includes("/children"))
      return Response.json({ directory: root, items, total: 2, limit: 1000, offset: 0 });
    const item = items.find(({ id }) => url === `/api/v1/nodes/${id}`);
    if (item?.id === 12) return held.then(() => Response.json(item));
    return item && Response.json(item);
  });
  render(App);
  await fireEvent.click(await screen.findByRole("cell", { name: "a.pdf" }));
  await fireEvent.click(await screen.findByRole("button", { name: "Open" }));
  const dialog = await screen.findByRole("dialog", { name: "Read a.pdf" });
  const redact = await within(dialog).findByRole<HTMLButtonElement>("button", {
    name: "Redact PDF",
  });
  await waitFor(() => expect(redact.disabled).toBe(false));
  await fireEvent.click(
    within(within(dialog).getByRole("navigation", { name: "Reader navigation" })).getByRole(
      "button",
      { name: "Next" },
    ),
  );
  expect(redact.disabled).toBe(true);
  release();
  await screen.findByRole("dialog", { name: "Read b.pdf" });
  await waitFor(() =>
    expect(
      within(dialog).getByRole<HTMLButtonElement>("button", { name: "Redact PDF" }).disabled,
    ).toBe(false),
  );
});

it("keeps the reader steps when a focus refresh brings a new version of the open file", async () => {
  history.replaceState(null, "", `/#${credentials}`);
  const items = [
    { ...listedFile, id: 10, name: "a.pdf", path: "/a.pdf", mime_type: "application/pdf" },
    { ...listedFile, id: 12, name: "b.pdf", path: "/b.pdf", mime_type: "application/pdf" },
  ];
  api((url) => {
    if (url.includes("/children"))
      return Response.json({ directory: root, items, total: 2, limit: 1000, offset: 0 });
    const item = items.find(({ id }) => url === `/api/v1/nodes/${id}`);
    return item && Response.json(item);
  });
  render(App);
  await fireEvent.click(await screen.findByRole("cell", { name: "a.pdf" }));
  await fireEvent.click(await screen.findByRole("button", { name: "Open" }));
  const dialog = await screen.findByRole("dialog", { name: "Read a.pdf" });
  items[0] = {
    ...items[0]!,
    name: "a-v2.pdf",
    path: "/a-v2.pdf",
    current_version_id: "11111111-1111-4111-8111-111111111111",
    revision: items[0]!.revision + 1,
  };
  window.dispatchEvent(new Event("focus"));
  await screen.findByRole("cell", { name: "a-v2.pdf" });
  const nav = within(within(dialog).getByRole("navigation", { name: "Reader navigation" }));
  expect(nav.getByText("Document 1 of 2")).toBeTruthy();
  await fireEvent.click(nav.getByRole("button", { name: "Next" }));
  await screen.findByRole("dialog", { name: "Read b.pdf" });
});
