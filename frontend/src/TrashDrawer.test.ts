import { afterEach, expect, it, vi } from "vite-plus/test";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/svelte";
import TrashDrawer from "./TrashDrawer.svelte";
import { clearToasts, getToasts } from "./toast.svelte.js";

afterEach(() => {
  cleanup();
  clearToasts();
  vi.restoreAllMocks();
  Reflect.deleteProperty(Element.prototype, "scrollIntoView");
});

function serveTrash(ids: () => number[]) {
  return vi.spyOn(globalThis, "fetch").mockImplementation(async (input) => {
    const params = new URL(String(input), "http://example.com").searchParams;
    const after = Number(params.get("after_id")) || Infinity;
    const rest = ids().filter((id) => id < after);
    const items = rest.slice(0, 100).map((id) => ({
      id,
      name: `Item ${id}`,
      kind: "file",
      size: 1,
      revision: 1,
      created_at: "2026-07-28T12:00:00Z",
      modified_at: "2026-07-28T12:00:00Z",
      trashed_at: "2026-07-28T12:01:00Z",
    }));
    return Response.json({
      items,
      total: ids().length,
      limit: 100,
      offset: 0,
      ...(rest.length > 100
        ? { next_id: items.at(-1)!.id, next_trashed_at: "2026-07-28T12:01:00Z" }
        : {}),
    });
  });
}

it("keeps the next item reachable when another client restores a preceding item", async () => {
  let ids = Array.from({ length: 101 }, (_, i) => 101 - i);
  serveTrash(() => ids);
  render(TrashDrawer, {
    session: "session",
    currentSession: () => "session",
    onclose: vi.fn(),
    onrestored: vi.fn(),
    onauthfailure: vi.fn(),
  });
  await screen.findByText("Item 101");
  ids = ids.filter((id) => id !== 101);
  await fireEvent.click(screen.getByRole("button", { name: "Next" }));
  expect(await screen.findByText("Item 1")).toBeTruthy();
  expect(screen.getAllByRole("listitem")).toHaveLength(1);
});

it("returns straight to page 1 when a later page is empty", async () => {
  let ids = Array.from({ length: 301 }, (_, i) => 301 - i);
  const fetchMock = serveTrash(() => ids);
  render(TrashDrawer, {
    session: "session",
    currentSession: () => "session",
    onclose: vi.fn(),
    onrestored: vi.fn(),
    onauthfailure: vi.fn(),
  });
  await screen.findByText("Page 1 · 301 items");
  for (const number of [2, 3, 4]) {
    await fireEvent.click(screen.getByRole("button", { name: "Next" }));
    await screen.findByText(`Page ${number} · 301 items`);
  }
  ids = ids.slice(0, 150);
  fetchMock.mockClear();
  await fireEvent.click(screen.getByRole("button", { name: "Refresh recoverable trash" }));
  expect(await screen.findByText("Page 1 · 150 items")).toBeTruthy();
  expect(fetchMock).toHaveBeenCalledTimes(2);
});

it("pages through trash, retries a failed read, and returns to page 1 after restore empties a page", async () => {
  const scrollIntoView = vi.fn();
  Object.defineProperty(Element.prototype, "scrollIntoView", {
    configurable: true,
    value: scrollIntoView,
  });
  const node = (id: number) => ({
    id,
    name: `Item ${id}`,
    kind: "file",
    size: 1,
    revision: 3,
    created_at: "2026-07-28T12:00:00Z",
    modified_at: "2026-07-28T12:00:00Z",
    trashed_at: "2026-07-28T12:01:00Z",
  });
  const first = Array.from({ length: 100 }, (_, i) => node(i + 1));
  let total = 101;
  let failNext = true;
  const fetchMock = vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init) => {
    const url = String(input);
    if (!url.startsWith("/api/v1/trash?")) {
      expect(new Headers(init?.headers).get("If-Match")).toBe("3");
      total = 100;
      return Response.json({ ...node(101), revision: 4, trashed_at: undefined, path: "/Item 101" });
    }
    const offset = new URL(url, "http://example.com").searchParams.has("after_id") ? 100 : 0;
    if (offset === 100 && failNext) {
      failNext = false;
      return Response.json({ detail: "Read failed" }, { status: 503 });
    }
    return Response.json({
      items: offset === 0 ? first : total > 100 ? [node(101)] : [],
      total,
      limit: 100,
      offset,
      ...(offset === 0 && total > 100
        ? { next_id: 100, next_trashed_at: "2026-07-28T12:01:00Z" }
        : {}),
    });
  });
  render(TrashDrawer, {
    session: "short-lived",
    currentSession: () => "short-lived",
    onclose: vi.fn(),
    onrestored: vi.fn(),
    onauthfailure: vi.fn(),
  });
  expect(await screen.findByText("Page 1 · 101 items")).toBeTruthy();
  expect(screen.queryByText(/docbank trash list/)).toBeNull();
  await fireEvent.click(screen.getByRole("button", { name: "Refresh recoverable trash" }));
  await waitFor(() =>
    expect((screen.getByRole("button", { name: "Next" }) as HTMLButtonElement).disabled).toBe(
      false,
    ),
  );
  expect(scrollIntoView).not.toHaveBeenCalled();
  await fireEvent.click(screen.getByRole("button", { name: "Next" }));
  const alert = await screen.findByRole("alert");
  expect(alert.textContent).toBe("Read failed");
  expect(
    alert.compareDocumentPosition(screen.getByRole("list")) & Node.DOCUMENT_POSITION_FOLLOWING,
  ).toBeTruthy();
  expect(screen.getByText("Page 1 · 101 items")).toBeTruthy();
  expect(scrollIntoView).not.toHaveBeenCalled();
  await fireEvent.click(screen.getByRole("button", { name: "Next" }));
  expect(await screen.findByText("Page 2 · 101 items")).toBeTruthy();
  await waitFor(() => expect(scrollIntoView).toHaveBeenCalledTimes(1));
  expect(scrollIntoView).toHaveBeenLastCalledWith({ block: "start" });
  expect((screen.getByRole("button", { name: "Next" }) as HTMLButtonElement).disabled).toBe(true);
  await fireEvent.click(screen.getByRole("button", { name: "Previous" }));
  expect(await screen.findByText("Page 1 · 101 items")).toBeTruthy();
  await waitFor(() => expect(scrollIntoView).toHaveBeenCalledTimes(2));
  await fireEvent.click(screen.getByRole("button", { name: "Next" }));
  expect(await screen.findByText("Page 2 · 101 items")).toBeTruthy();
  await waitFor(() =>
    expect((screen.getByRole("button", { name: "Restore" }) as HTMLButtonElement).disabled).toBe(
      false,
    ),
  );
  await fireEvent.click(await screen.findByRole("button", { name: "Restore" }));
  expect(fetchMock.mock.calls.map(([input]) => String(input))).toContain(
    "/api/v1/nodes/101/restore",
  );
  expect(await screen.findByText("Item 1")).toBeTruthy();
  expect(screen.queryByRole("button", { name: "Next" })).toBeNull();
  const urls = fetchMock.mock.calls.map(([input]) => String(input));
  expect(urls.slice(-2).every((url) => url.startsWith("/api/v1/trash?"))).toBe(true);
  expect(urls.at(-2)).toContain("after_id=100");
  expect(urls.at(-1)).not.toContain("after_id");
});

it.each([1, 3])(
  "shows a recoverable photo group with %s files and refreshes after restoring it",
  async (count) => {
    const trashed = {
      id: 42,
      parent_id: 1,
      name: "quarterly-report.txt",
      kind: "file",
      current_version_id: "11111111-1111-4111-8111-111111111111",
      blob_hash: "a".repeat(64),
      size: 74,
      mime_type: "text/plain",
      revision: 3,
      created_at: "2026-07-28T12:00:00Z",
      modified_at: "2026-07-28T12:00:00Z",
      trashed_at: "2026-07-28T12:01:00Z",
      photo_asset_id: "11111111-1111-4111-8111-111111111112",
      photo_file_count: count,
    };
    const restored = {
      ...trashed,
      name: "quarterly-report (2).txt",
      revision: 4,
      modified_at: "2026-07-28T12:02:00Z",
      trashed_at: undefined,
      path: "/Reports/quarterly-report (2).txt",
    };
    let restoredOnServer = false;
    const fetchMock = vi.spyOn(globalThis, "fetch").mockImplementation(
      async (input) =>
        new Response(
          JSON.stringify(
            String(input).startsWith("/api/v1/trash?")
              ? {
                  items: restoredOnServer ? [] : [trashed],
                  total: restoredOnServer ? 0 : 1,
                  limit: 1000,
                  offset: 0,
                }
              : ((restoredOnServer = true), restored),
          ),
          { status: 200, headers: { "Content-Type": "application/json" } },
        ),
    );
    const onrestored = vi.fn();

    render(TrashDrawer, {
      session: "short-lived",
      currentSession: () => "short-lived",
      onclose: vi.fn(),
      onrestored,
      onauthfailure: vi.fn(),
    });

    expect(await screen.findByText("quarterly-report.txt")).toBeTruthy();
    expect(screen.getByText(`Photo · ${count} trashed file${count === 1 ? "" : "s"}`)).toBeTruthy();
    await fireEvent.click(screen.getByRole("button", { name: "Restore" }));
    expect(screen.queryByRole("dialog", { name: /^Restore/ })).toBeNull();

    await waitFor(() => expect(onrestored).toHaveBeenCalledWith(restored, expect.any(String)));
    expect(await screen.findByText("Trash is empty")).toBeTruthy();
    const [, request] = fetchMock.mock.calls[1] ?? [];
    expect(new Headers(request?.headers).get("If-Match")).toBe("3");
  },
);

it("drops stale trash rows when the refresh after a successful restore fails", async () => {
  const photo = {
    id: 42,
    name: "capture.jpg",
    kind: "file",
    size: 74,
    revision: 3,
    created_at: "2026-07-28T12:00:00Z",
    modified_at: "2026-07-28T12:00:00Z",
    trashed_at: "2026-07-28T12:01:00Z",
    photo_asset_id: "11111111-1111-4111-8111-111111111112",
    photo_file_count: 3,
  };
  const folder = {
    ...photo,
    id: 43,
    name: "Companions",
    kind: "dir",
    photo_asset_id: undefined,
    photo_file_count: undefined,
  };
  const receipt = { ...photo, revision: 4, trashed_at: undefined, path: "/Photos/capture.jpg" };
  const remaining = { ...folder, id: 44, name: "Remaining folder" };
  const listing = (items: (typeof folder)[]) =>
    new Response(JSON.stringify({ items, total: items.length, limit: 1000, offset: 0 }));
  let finishRead!: (response: Response) => void;
  vi.spyOn(globalThis, "fetch")
    .mockResolvedValueOnce(
      new Response(JSON.stringify({ items: [photo, folder], total: 2, limit: 1000, offset: 0 })),
    )
    .mockResolvedValueOnce(new Response(JSON.stringify(receipt)))
    .mockImplementationOnce(() => new Promise((resolve) => (finishRead = resolve)))
    .mockResolvedValueOnce(listing([remaining]));
  const onrestored = vi.fn();
  render(TrashDrawer, {
    session: "short-lived",
    currentSession: () => "short-lived",
    onclose: vi.fn(),
    onrestored,
    onauthfailure: vi.fn(),
  });
  expect(await screen.findByText("capture.jpg")).toBeTruthy();
  expect(screen.getByText("Companions")).toBeTruthy();
  await fireEvent.click(screen.getAllByRole("button", { name: "Restore" })[0]);
  await waitFor(() => expect(onrestored).toHaveBeenCalledWith(receipt, expect.any(String)));
  expect(screen.queryByRole("dialog", { name: /^Restore/ })).toBeNull();
  await waitFor(() => expect(screen.queryByText("capture.jpg")).toBeNull());
  expect(screen.queryByText("Companions")).toBeNull();
  expect(screen.queryByRole("button", { name: "Restore" })).toBeNull();
  finishRead(
    new Response(JSON.stringify({ detail: "Trash refresh unavailable" }), { status: 503 }),
  );
  expect(await screen.findByRole("alert")).toHaveProperty(
    "textContent",
    "Trash refresh unavailable",
  );
  expect(screen.queryByRole("button", { name: "Restore" })).toBeNull();
  await fireEvent.click(screen.getByRole("button", { name: "Try again" }));
  expect(await screen.findByText("Remaining folder")).toBeTruthy();
  expect(screen.getAllByRole("button", { name: "Restore" })).toHaveLength(1);
  expect(screen.queryByText("capture.jpg")).toBeNull();
  expect(screen.queryByText("Companions")).toBeNull();
  expect(onrestored).toHaveBeenCalledTimes(1);
});

it("keeps stale restore authority visible for a fresh decision", async () => {
  const trashed = {
    id: 42,
    name: "quarterly-report.txt",
    kind: "file",
    size: 74,
    revision: 3,
    created_at: "2026-07-28T12:00:00Z",
    modified_at: "2026-07-28T12:00:00Z",
    trashed_at: "2026-07-28T12:01:00Z",
  };
  vi.spyOn(globalThis, "fetch").mockImplementation(async (input) => {
    if (String(input).startsWith("/api/v1/trash?")) {
      return new Response(JSON.stringify({ items: [trashed], total: 1, limit: 1000, offset: 0 }), {
        status: 200,
        headers: { "Content-Type": "application/json" },
      });
    }
    return new Response(
      JSON.stringify({
        status: 412,
        code: "stale_revision",
        detail: "node changed; refresh trash before restoring it",
      }),
      {
        status: 412,
        headers: { "Content-Type": "application/problem+json" },
      },
    );
  });

  render(TrashDrawer, {
    session: "short-lived",
    currentSession: () => "short-lived",
    onclose: vi.fn(),
    onrestored: vi.fn(),
    onauthfailure: vi.fn(),
  });

  await fireEvent.click(await screen.findByRole("button", { name: "Restore" }));
  await waitFor(() =>
    expect(getToasts().map((toast) => toast.message)).toEqual([
      "node changed; refresh trash before restoring it",
    ]),
  );
  expect(getToasts()[0]!.tone).toBe("danger");
  expect(screen.getByText("quarterly-report.txt")).toBeTruthy();
  expect((screen.getByRole("button", { name: "Restore" }) as HTMLButtonElement).disabled).toBe(
    false,
  );
});

it.each([
  "failure after rerender",
  "success after session ends",
  "success after drawer closes",
  "failure after drawer closes",
] as const)("handles a late restore response for the current session: %s", async (scenario) => {
  const trashed = {
    id: 42,
    name: "quarterly-report.txt",
    kind: "file",
    size: 74,
    revision: 3,
    created_at: "2026-07-28T12:00:00Z",
    modified_at: "2026-07-28T12:00:00Z",
    trashed_at: "2026-07-28T12:01:00Z",
  };
  let finishRestore!: (response: Response) => void;
  const fetchMock = vi
    .spyOn(globalThis, "fetch")
    .mockResolvedValueOnce(
      new Response(JSON.stringify({ items: [trashed], total: 1, limit: 1000, offset: 0 })),
    )
    .mockImplementationOnce(() => new Promise((resolve) => (finishRestore = resolve)));
  const onauthfailure = vi.fn();
  const onrestored = vi.fn();
  let currentSession = "old-session";
  const restored = {
    ...trashed,
    revision: 4,
    trashed_at: undefined,
    path: "/quarterly-report.txt",
  };
  const view = render(TrashDrawer, {
    session: "old-session",
    currentSession: () => currentSession,
    onclose: vi.fn(),
    onrestored,
    onauthfailure,
  });

  await fireEvent.click(await screen.findByRole("button", { name: "Restore" }));
  if (scenario === "failure after rerender") {
    currentSession = "new-session";
    await view.rerender({ session: "new-session" });
    finishRestore(Response.json({ detail: "Restore failed" }, { status: 500 }));
    await waitFor(() =>
      expect((screen.getByRole("button", { name: "Restore" }) as HTMLButtonElement).disabled).toBe(
        false,
      ),
    );
  } else {
    if (scenario === "success after session ends") currentSession = "";
    view.unmount();
    finishRestore(
      scenario === "failure after drawer closes"
        ? Response.json({ detail: "Restore failed" }, { status: 500 })
        : Response.json(restored),
    );
    await new Promise((resolve) => setTimeout(resolve, 0));
  }
  if (scenario === "failure after drawer closes") {
    expect(getToasts().map((toast) => toast.message)).toEqual(["Restore failed"]);
    expect(getToasts()[0]!.tone).toBe("danger");
  } else expect(getToasts()).toEqual([]);
  expect(onauthfailure).not.toHaveBeenCalled();
  if (scenario === "success after drawer closes") {
    expect(onrestored).toHaveBeenCalledExactlyOnceWith(restored, "Restored to /");
  } else expect(onrestored).not.toHaveBeenCalled();
  expect(fetchMock).toHaveBeenCalledTimes(2);
});
