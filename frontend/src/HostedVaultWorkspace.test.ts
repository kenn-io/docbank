import { afterEach, expect, it, vi } from "vite-plus/test";
import { cleanup, fireEvent, render, screen, within } from "@testing-library/svelte";
import HostedVaultWorkspace from "./HostedVaultWorkspace.svelte";

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

const node = (
  id: number,
  name: string,
  kind: "dir" | "file",
  path: string,
  parent_id?: number,
) => ({
  id,
  name,
  kind,
  path,
  parent_id,
  revision: 1,
  size: 0,
  modified_at: "2026-09-11T12:00:00Z",
});
const root = node(1, "", "dir", "/");
const reports = node(2, "Reports", "dir", "/Reports", 1);

type Operation = "lookup" | "listing" | "search";

// A vault holding one empty Reports folder. `failing` makes one kind of read answer with `status`.
function installVault() {
  const vault = { failing: undefined as Operation | undefined, status: 500, hits: false };
  const requests: string[] = [];
  vi.stubGlobal(
    "ResizeObserver",
    class {
      observe() {}
      unobserve() {}
      disconnect() {}
    },
  );
  vi.spyOn(globalThis, "fetch").mockImplementation(async (input) => {
    const url = decodeURIComponent(String(input));
    requests.push(url.slice(url.indexOf("/api/v1/") + "/api/v1/".length));
    const operation: Operation | undefined = url.includes("/path?")
      ? "lookup"
      : url.includes("/children?")
        ? "listing"
        : url.includes("/search?")
          ? "search"
          : undefined;
    if (operation && operation === vault.failing)
      return Response.json({ detail: "synthetic failure" }, { status: vault.status });
    if (operation === "lookup") return Response.json(url.includes("/Reports") ? reports : root);
    if (operation === "listing") {
      const directory = url.includes("/nodes/2/") ? reports : root;
      const items = directory === root ? [reports] : [];
      return Response.json({ directory, items, total: items.length, limit: 1000, offset: 0 });
    }
    if (operation === "search") {
      const hits = vault.hits ? [{ node: reports, path: "/Reports", match: "name" }] : [];
      return Response.json({ hits, limit: 1000, truncated: false });
    }
    return Response.json(reports);
  });
  const onauthfailure = vi.fn();
  const open = () =>
    render(HostedVaultWorkspace, {
      session: "synthetic",
      vault: {
        provider: "example",
        vaultID: "11111111-1111-4111-8111-111111111111",
        name: "Archive",
        origin: "https://vault.example.com",
        browserOrigin: "https://vault.example.com",
        configRevision: "",
      },
      uploadChannel: null,
      uploadConnectionState: "connected",
      onopennav: () => {},
      onreconnectupload: () => {},
      onauthfailure,
      onbacktolocal: () => {},
      onrefreshvaults: () => {},
    });
  return Object.assign(vault, { requests, open, onauthfailure });
}

async function searchFor(text: string) {
  const search = screen.getByRole("searchbox", { name: "Search documents in Archive" });
  await fireEvent.input(search, { target: { value: text } });
  await fireEvent.submit(search.closest("form")!);
}

async function expectFailedLoad() {
  await screen.findByText("Can't load documents");
  expect(screen.getByText("Error code: 500")).toBeTruthy();
  expect(screen.getByRole("button", { name: /^Copy details/ })).toBeTruthy();
  expect(screen.queryByText("synthetic failure")).toBeNull();
  expect(screen.queryByText("Empty folder")).toBeNull();
  expect(screen.queryByText(/^0 items/)).toBeNull();
}

const tryAgain = () => fireEvent.click(screen.getByRole("button", { name: "Try again" }));

it.each(["lookup", "listing"] as const)("retries a failed root %s", async (operation) => {
  const vault = installVault();
  vault.failing = operation;
  vault.open();
  await expectFailedLoad();

  vault.failing = undefined;
  await tryAgain();
  expect(await screen.findByRole("cell", { name: "Reports" })).toBeTruthy();
  expect(screen.queryByText("Can't load documents")).toBeNull();
});

it("retries a failed search with its query", async () => {
  const vault = installVault();
  vault.open();
  await fireEvent.doubleClick(await screen.findByRole("cell", { name: "Reports" }));
  await screen.findByText("Empty folder");
  vault.failing = "search";
  await searchFor("alpha");
  await expectFailedLoad();

  vault.failing = undefined;
  vault.hits = true;
  vault.requests.length = 0;
  await tryAgain();
  expect(await screen.findByRole("cell", { name: /\/Reports/ })).toBeTruthy();
  expect(vault.requests[0]).toBe("search?q=alpha&limit=1000");
});

it("shows the folder again after clearing a failed first search", async () => {
  const vault = installVault();
  vault.open();
  await fireEvent.doubleClick(await screen.findByRole("cell", { name: "Reports" }));
  await screen.findByText("Empty folder");
  vault.failing = "search";
  await searchFor("alpha");
  await screen.findByText("Can't load documents");

  await searchFor("");
  expect(await screen.findByText("Empty folder")).toBeTruthy();
  expect(screen.queryByText("Can't load documents")).toBeNull();
});

it.each(["lookup", "listing"] as const)(
  "retries the folder whose breadcrumb %s failed",
  async (operation) => {
    const vault = installVault();
    vault.open();
    await fireEvent.doubleClick(await screen.findByRole("cell", { name: "Reports" }));
    await screen.findByText("Empty folder");
    vault.failing = operation;
    const crumbs = screen.getByRole("navigation", { name: "Folder path" });
    await fireEvent.click(within(crumbs).getByRole("button", { name: "Archive" }));
    await expectFailedLoad();

    vault.failing = undefined;
    await tryAgain();
    expect(await screen.findByRole("cell", { name: "Reports" })).toBeTruthy();
  },
);

it("keeps the rows and the error banner when a search fails over a list", async () => {
  const vault = installVault();
  vault.open();
  await screen.findByRole("cell", { name: "Reports" });

  vault.failing = "search";
  await searchFor("alpha");
  expect((await screen.findByRole("alert")).textContent).toContain("synthetic failure");
  expect(screen.getByRole("cell", { name: "Reports" })).toBeTruthy();
  expect(screen.queryByText("Can't load documents")).toBeNull();
});

it("hands a refused session to the sign-in handler", async () => {
  const vault = installVault();
  vault.failing = "lookup";
  vault.status = 401;
  vault.open();

  await vi.waitFor(() => expect(vault.onauthfailure).toHaveBeenCalledOnce());
  expect(screen.queryByText("Can't load documents")).toBeNull();
});
