import type { ComponentProps } from "svelte";
import { createHash } from "node:crypto";
import { afterEach, beforeEach, expect, it, vi } from "vite-plus/test";
import { cleanup, fireEvent, render, screen, within } from "@testing-library/svelte";
import SavedQueriesDrawer from "./SavedQueriesDrawer.svelte";
import { drawerPage } from "./drawerNavigation.js";
import { subscribeSavedQueries } from "./savedQueries.js";
import { canonicalHighlightSet, parseQuery } from "./query.js";
import { clearToasts, getToasts } from "./toast.svelte.js";

const canonical =
  '{"filters":{"extensions":["pdf"],"no_tags":true},"mode":"hybrid","sort":{"direction":"desc","field":"size"},"syntax":"advanced","text":"alpha OR beta","v":1}';
const record = {
  id: "11111111-1111-4111-8111-111111111111",
  name: "Review PDFs",
  description: "Synthetic query",
  kind: "query",
  payload: JSON.parse(canonical),
  revision: 2,
  fingerprint: `sha256:${createHash("sha256").update(canonical).digest("hex")}`,
  created_at: "2026-01-01T00:00:00Z",
  updated_at: "2026-01-01T00:00:00Z",
};
const json = (value: unknown, revision = 2) =>
  Response.json(value, { headers: { ETag: `"${revision}"` } });

beforeEach(() => {
  localStorage.clear();
});
afterEach(() => {
  cleanup();
  clearToasts();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

function open(onload = vi.fn()) {
  mountSavedQueriesDrawer({ initialQuery: parseQuery("{}"), onload });
  return onload;
}

type SavedQueriesDrawerProps = ComponentProps<typeof SavedQueriesDrawer>;
const mountSavedQueriesDrawer = (
  props: Omit<SavedQueriesDrawerProps, "session" | "onload" | "onclose" | "onauthfailure"> &
    Partial<SavedQueriesDrawerProps>,
) =>
  render(SavedQueriesDrawer, {
    session: "session",
    onload: vi.fn(),
    onclose: vi.fn(),
    onauthfailure: vi.fn(),
    ...props,
  });

it("refreshes other definition views when refreshing searches", async () => {
  vi.spyOn(globalThis, "fetch").mockImplementation(async () =>
    json({ items: [record], total: 1, limit: 100, offset: 0 }),
  );
  open();
  await screen.findByText("Review PDFs");
  const refresh = vi.fn();
  const unsubscribe = subscribeSavedQueries(refresh);
  try {
    await fireEvent.click(screen.getByRole("button", { name: "Refresh searches" }));
    expect(refresh).toHaveBeenCalledWith("session");
  } finally {
    unsubscribe();
  }
});

it("loads a complete definition and saves it without silently executing it", async () => {
  const fetch = vi.spyOn(globalThis, "fetch").mockImplementation(async (_url, request) => {
    if (request?.method === "POST") {
      const body = JSON.parse(String(request.body));
      expect(body.payload).toEqual(JSON.parse(canonical));
      return json({ ...record, ...body, revision: 1 }, 1);
    }
    return json({ items: [record], total: 1, limit: 100, offset: 0 });
  });
  const onload = open();
  await fireEvent.click(await screen.findByRole("button", { name: "Rename Review PDFs" }));
  await fireEvent.click(screen.getByText("Edit as JSON"));
  expect(
    JSON.parse((screen.getByLabelText("Complete query JSON") as HTMLTextAreaElement).value),
  ).toEqual(JSON.parse(canonical));
  await fireEvent.click(screen.getByRole("button", { name: "Keep query draft" }));
  expect(onload).toHaveBeenCalledWith(parseQuery(canonical));
  onload.mockClear();
  await fireEvent.input(screen.getByLabelText("Definition name"), {
    target: { value: "Copy of review" },
  });
  await fireEvent.click(screen.getByRole("button", { name: "Save as new" }));
  await screen.findByText(/Saved Copy of review/);
  expect(onload).not.toHaveBeenCalled();
  expect(fetch.mock.calls.some(([url]) => String(url).includes("/search"))).toBe(false);
});

it("preserves an unrelated unsaved editor when deleting a definition", async () => {
  vi.spyOn(globalThis, "fetch").mockImplementation(async (_url, request) =>
    request?.method === "DELETE"
      ? json(record)
      : json({ items: [record], total: 1, limit: 100, offset: 0 }),
  );
  open();
  await fireEvent.click(screen.getByRole("button", { name: "New highlight list" }));
  await fireEvent.input(screen.getByLabelText("Definition name"), {
    target: { value: "Unfinished query" },
  });
  await fireEvent.input(screen.getByLabelText("Term 1"), { target: { value: "retain me" } });
  await fireEvent.click(await screen.findByRole("button", { name: "Delete Review PDFs" }));
  await fireEvent.click(screen.getByRole("button", { name: "Confirm deletion" }));
  await screen.findByText(/^Deleted Review PDFs/);
  expect((screen.getByLabelText("Definition name") as HTMLInputElement).value).toBe(
    "Unfinished query",
  );
  expect((screen.getByLabelText("Term 1") as HTMLInputElement).value).toBe("retain me");
});

it.each(["Save as new", "Save changes"])(
  "reloads committed NFC-divergent names after %s before another save",
  async (action) => {
    let current = record;
    vi.spyOn(globalThis, "fetch").mockImplementation(async (_url, request) => {
      if (request?.method && request.method !== "GET") {
        current = { ...record, name: "\u1ea0", revision: action === "Save as new" ? 1 : 3 };
        return json(current, current.revision);
      }
      return json({ items: [current], total: 1, limit: 100, offset: 0 });
    });
    open();
    await fireEvent.click(await screen.findByRole("button", { name: "Rename Review PDFs" }));
    await fireEvent.input(screen.getByLabelText("Definition name"), {
      target: { value: "\u{20041}\u0323" },
    });
    await fireEvent.click(screen.getByRole("button", { name: action }));
    await screen.findByRole("alert");
    await screen.findByRole("button", { name: "Rename \u1ea0" });
    expect(
      (screen.getByRole("button", { name: "Save changes" }) as HTMLButtonElement).disabled,
    ).toBe(true);
    expect(
      (screen.getByRole("button", { name: "Save as new" }) as HTMLButtonElement).disabled,
    ).toBe(true);
    await fireEvent.click(screen.getByRole("button", { name: "Rename \u1ea0" }));
    expect((screen.getByLabelText("Definition name") as HTMLInputElement).value).toBe("\u1ea0");
    expect(
      (screen.getByRole("button", { name: "Save changes" }) as HTMLButtonElement).disabled,
    ).toBe(false);
  },
);

it("keeps stale rename and named revision-bound deletion failures visible", async () => {
  const fetch = vi.spyOn(globalThis, "fetch").mockImplementation(async (_url, request) => {
    if (request?.method && request.method !== "GET")
      return Response.json(
        {
          detail: "Changed elsewhere; reload the definition",
          code: "stale_revision",
        },
        { status: 412 },
      );
    return json({ items: [record], total: 1, limit: 100, offset: 0 });
  });
  open();
  await fireEvent.click(await screen.findByRole("button", { name: "Rename Review PDFs" }));
  await fireEvent.input(screen.getByLabelText("Definition name"), { target: { value: "Renamed" } });
  await fireEvent.click(screen.getByRole("button", { name: "Save changes" }));
  expect((await screen.findByRole("alert")).textContent).toContain("Changed elsewhere");
  await fireEvent.click(screen.getByRole("button", { name: "Delete Review PDFs" }));
  await fireEvent.click(screen.getByRole("button", { name: "Confirm deletion" }));
  expect((await screen.findByRole("alert")).textContent).toContain("Changed elsewhere");
  expect(screen.queryByText(/^Deleted /)).toBeNull();
  const mutations = fetch.mock.calls.filter(
    ([, request]) => request?.method && request.method !== "GET",
  );
  expect(mutations).toHaveLength(2);
  expect(new Headers(mutations[1][1]?.headers).get("If-Match")).toBe('"2"');
});

it("edits bounded highlight terms without offering execution", async () => {
  vi.spyOn(globalThis, "fetch").mockResolvedValue(
    json({ items: [], total: 0, limit: 100, offset: 0 }),
  );
  open();
  await fireEvent.click(screen.getByRole("button", { name: "New highlight list" }));
  await fireEvent.input(screen.getByLabelText("Definition name"), {
    target: { value: "Key terms" },
  });
  await fireEvent.input(screen.getByLabelText("Term 1"), { target: { value: "alpha" } });
  await fireEvent.input(screen.getByLabelText("Color 1"), { target: { value: "red" } });
  await fireEvent.click(screen.getByRole("button", { name: "Save as new" }));
  expect((await screen.findByRole("alert")).textContent).toContain("#rrggbb");
  expect(screen.queryByRole("button", { name: /run/i })).toBeNull();
  expect(screen.queryByRole("button", { name: "Keep query draft" })).toBeNull();
});

it("opens the exact saved payload through the explicit query-editor action", async () => {
  vi.spyOn(globalThis, "fetch").mockResolvedValue(
    json({ items: [record], total: 1, limit: 100, offset: 0 }),
  );
  const onopenquery = vi.fn();
  mountSavedQueriesDrawer({ initialQuery: parseQuery("{}"), onopenquery });
  await fireEvent.click(await screen.findByRole("button", { name: "Run Review PDFs" }));
  expect(onopenquery).toHaveBeenCalledWith(JSON.parse(canonical));
});

it("reports a change that finishes after the Searches page is left", async () => {
  const onauthfailure = vi.fn();
  const settle: Array<(response: Response) => void> = [];
  vi.spyOn(globalThis, "fetch").mockImplementation(async (_url, request) =>
    request?.method && request.method !== "GET"
      ? new Promise<Response>((resolve) => settle.push(resolve))
      : json({ items: [record], total: 1, limit: 100, offset: 0 }),
  );
  for (const response of [
    Response.json(
      { detail: "Changed elsewhere", code: "stale_revision" },
      {
        status: 412,
      },
    ),
    json({ ...record, name: "Renamed", revision: 3 }, 3),
    Response.json({ detail: "Session expired" }, { status: 401 }),
  ]) {
    const view = mountSavedQueriesDrawer({ initialQuery: parseQuery("{}"), onauthfailure });
    await fireEvent.click(await screen.findByRole("button", { name: "Rename Review PDFs" }));
    await fireEvent.input(screen.getByLabelText("Definition name"), {
      target: { value: "Renamed" },
    });
    await fireEvent.click(screen.getByRole("button", { name: "Save changes" }));
    await vi.waitFor(() => expect(settle).toHaveLength(1));
    view.unmount();
    settle.shift()!(response);
  }
  await vi.waitFor(() =>
    expect(getToasts().map(({ message, tone }) => ({ message, tone }))).toEqual([
      { message: expect.stringContaining("Changed elsewhere"), tone: "danger" },
      { message: "Saved Renamed.", tone: "neutral" },
    ]),
  );
  await vi.waitFor(() =>
    expect(onauthfailure).toHaveBeenCalledWith(expect.objectContaining({ status: 401 })),
  );
});

it("refreshes a reopened Searches page when an earlier change finishes", async () => {
  const renamed = { ...record, name: "Renamed", revision: 3 };
  let finish!: () => void;
  let saved = false;
  const revisions: (string | null)[] = [];
  vi.spyOn(globalThis, "fetch").mockImplementation(async (_url, request) => {
    if (request?.method && request.method !== "GET") {
      revisions.push(new Headers(request.headers).get("If-Match"));
      if (saved) return json({ ...renamed, name: "Again", revision: 4 }, 4);
      return new Promise<Response>((resolve) => {
        finish = () => {
          saved = true;
          resolve(json(renamed, 3));
        };
      });
    }
    return json({ items: [saved ? renamed : record], total: 1, limit: 100, offset: 0 });
  });
  const first = mountSavedQueriesDrawer({ initialQuery: parseQuery("{}") });
  await fireEvent.click(await screen.findByRole("button", { name: "Rename Review PDFs" }));
  await fireEvent.input(screen.getByLabelText("Definition name"), { target: { value: "Renamed" } });
  await fireEvent.click(screen.getByRole("button", { name: "Save changes" }));
  await vi.waitFor(() => expect(finish).toBeTypeOf("function"));
  first.unmount();
  open();
  expect(await screen.findByRole("button", { name: "Rename Review PDFs" })).toBeTruthy();

  finish();
  expect(await screen.findByRole("button", { name: "Rename Renamed" })).toBeTruthy();
  expect(screen.queryByRole("button", { name: "Rename Review PDFs" })).toBeNull();
  await fireEvent.click(screen.getByRole("button", { name: "Rename Renamed" }));
  await fireEvent.input(screen.getByLabelText("Definition name"), { target: { value: "Again" } });
  await fireEvent.click(screen.getByRole("button", { name: "Save changes" }));
  await vi.waitFor(() => expect(revisions).toEqual(['"2"', '"3"']));
});

function openCreate(query = parseQuery("{}")) {
  mountSavedQueriesDrawer({ initialQuery: query, createSearch: true });
}

it("restores typed text per form after reopening, and clears it on save or Discard", async () => {
  vi.spyOn(globalThis, "fetch").mockImplementation(async (_url, request) => {
    if (request?.method === "POST") {
      const body = JSON.parse(String(request.body));
      const fingerprint = createHash("sha256").update(canonicalHighlightSet(body.payload));
      return json(
        {
          ...record,
          ...body,
          id: "22222222-2222-4222-8222-222222222222",
          fingerprint: `sha256:${fingerprint.digest("hex")}`,
          revision: 1,
        },
        1,
      );
    }
    return json({ items: [record], total: 1, limit: 100, offset: 0 });
  });
  const name = () => screen.getByLabelText("Definition name") as HTMLInputElement;
  open();
  await fireEvent.click(await screen.findByRole("button", { name: "Rename Review PDFs" }));
  await fireEvent.input(name(), { target: { value: "Edited item" } });
  await fireEvent.click(screen.getByRole("button", { name: "New highlight list" }));
  await fireEvent.input(name(), { target: { value: "Draft highlights" } });
  await fireEvent.input(screen.getByLabelText("Term 1"), { target: { value: "alpha" } });
  cleanup();
  open();
  expect(screen.queryByLabelText("Definition name")).toBeNull();
  await fireEvent.click(await screen.findByRole("button", { name: "Rename Review PDFs" }));
  expect(name().value).toBe("Edited item");
  await fireEvent.click(screen.getByRole("button", { name: "New highlight list" }));
  expect(name().value).toBe("Draft highlights");
  expect((screen.getByLabelText("Term 1") as HTMLInputElement).value).toBe("alpha");
  await fireEvent.click(screen.getByRole("button", { name: "Save as new" }));
  await screen.findByText("Saved Draft highlights.");
  await fireEvent.click(screen.getByRole("button", { name: "New highlight list" }));
  expect(name().value).toBe("");
  expect(screen.queryByRole("button", { name: "Discard" })).toBeNull();
  await fireEvent.input(name(), { target: { value: "Second thoughts" } });
  await fireEvent.click(screen.getByRole("button", { name: "Cancel" }));
  expect(screen.queryByLabelText("Definition name")).toBeNull();
  await fireEvent.click(screen.getByRole("button", { name: "New highlight list" }));
  expect(name().value).toBe("Second thoughts");
  await fireEvent.click(screen.getByRole("button", { name: "Discard" }));
  await fireEvent.click(screen.getByRole("button", { name: "New highlight list" }));
  expect(name().value).toBe("");
});

it("restores a new search's edited query for the same search, and opens another search as is", async () => {
  vi.spyOn(globalThis, "fetch").mockResolvedValue(
    json({ items: [], total: 0, limit: 100, offset: 0 }),
  );
  const queryJSON = () =>
    (screen.getByLabelText("Complete query JSON") as HTMLTextAreaElement).value;
  const same = parseQuery('{"text":"same"}');
  openCreate(same);
  await fireEvent.input(screen.getByLabelText("Definition name"), {
    target: { value: "Research" },
  });
  await fireEvent.click(screen.getByText("Edit as JSON"));
  await fireEvent.input(screen.getByLabelText("Complete query JSON"), {
    target: { value: "{unfinished" },
  });
  cleanup();
  openCreate(same);
  expect(screen.getByLabelText("Definition name")).toHaveProperty("value", "Research");
  await fireEvent.click(screen.getByText("Edit as JSON"));
  expect(queryJSON()).toBe("{unfinished");
  cleanup();
  const other = parseQuery('{"text":"other"}');
  openCreate(other);
  expect(screen.getByLabelText("Definition name")).toHaveProperty("value", "");
  await fireEvent.click(screen.getByText("Edit as JSON"));
  expect(JSON.parse(queryJSON())).toEqual(other);
});

it("keeps a separate draft for each search to save", async () => {
  vi.spyOn(globalThis, "fetch").mockResolvedValue(
    json({ items: [], total: 0, limit: 100, offset: 0 }),
  );
  const first = parseQuery('{"text":"first"}');
  const second = parseQuery('{"text":"second"}');
  for (const [query, value] of [
    [first, "First draft"],
    [second, "Second draft"],
  ] as const) {
    openCreate(query);
    await fireEvent.input(screen.getByLabelText("Definition name"), { target: { value } });
    cleanup();
  }
  openCreate(first);
  expect(screen.getByLabelText("Definition name")).toHaveProperty("value", "First draft");
});

it("keeps text typed after a reopened form's earlier save started", async () => {
  const saved = { ...record, name: "First", revision: 3 };
  let finish!: () => void;
  vi.spyOn(globalThis, "fetch").mockImplementation(async (_url, request) => {
    if (request?.method === "PATCH")
      return new Promise<Response>((resolve) => {
        finish = () => resolve(json(saved, 3));
      });
    return json({ items: [record], total: 1, limit: 100, offset: 0 });
  });
  const first = mountSavedQueriesDrawer({ initialQuery: parseQuery("{}") });
  await fireEvent.click(await screen.findByRole("button", { name: "Rename Review PDFs" }));
  await fireEvent.input(screen.getByLabelText("Definition name"), { target: { value: "First" } });
  await fireEvent.click(screen.getByRole("button", { name: "Save changes" }));
  await vi.waitFor(() => expect(finish).toBeTypeOf("function"));
  first.unmount();
  open();
  await fireEvent.click(await screen.findByRole("button", { name: "Rename Review PDFs" }));
  await fireEvent.input(screen.getByLabelText("Definition name"), { target: { value: "Second" } });
  finish();
  await vi.waitFor(() =>
    expect(getToasts().some((toast) => /Saved First/.test(toast.message))).toBe(true),
  );
  cleanup();
  open();
  await fireEvent.click(await screen.findByRole("button", { name: /^Rename / }));
  expect(screen.getByLabelText("Definition name")).toHaveProperty("value", "Second");
});

it("warns that a restored edit replaces a newer version, then saves against the current revision", async () => {
  const revisions: (string | null)[] = [];
  let current = record;
  vi.spyOn(globalThis, "fetch").mockImplementation(async (_url, request) => {
    if (request?.method === "PATCH") {
      revisions.push(new Headers(request.headers).get("If-Match"));
      return json({ ...current, name: "Mine", revision: 4 }, 4);
    }
    return json({ items: [current], total: 1, limit: 100, offset: 0 });
  });
  open();
  await fireEvent.click(await screen.findByRole("button", { name: "Rename Review PDFs" }));
  await fireEvent.input(screen.getByLabelText("Definition name"), { target: { value: "Mine" } });
  cleanup();
  current = { ...record, name: "Theirs", revision: 3 };
  open();
  await fireEvent.click(await screen.findByRole("button", { name: "Rename Theirs" }));
  expect(screen.getByLabelText("Definition name")).toHaveProperty("value", "Mine");
  // The warning is a visible warning inside the editor, directly above the buttons it concerns.
  const editor = screen.getByRole("region", { name: "Definition editor" });
  const warning = within(editor)
    .getByText(/Saving replaces the newer one/)
    .closest(".kit-notice")!;
  expect(warning.getAttribute("data-tone")).toBe("warning");
  const actions = screen.getByRole("button", { name: "Save changes" }).parentElement!;
  expect(warning.nextElementSibling).toBe(actions);
  cleanup();
  open();
  await fireEvent.click(await screen.findByRole("button", { name: "Rename Theirs" }));
  expect(screen.getByLabelText("Definition name")).toHaveProperty("value", "Mine");
  expect(screen.getByText(/Saving replaces the newer one/)).toBeTruthy();
  await fireEvent.click(screen.getByRole("button", { name: "Save changes" }));
  await vi.waitFor(() => expect(revisions).toEqual(['"3"']));
  await screen.findByText("Saved Mine.");
  expect(screen.queryByText(/Saving replaces the newer one/)).toBeNull();
});

it.each([false, true])(
  "returns from the delete question to the list on Escape (page: %s)",
  async (page) => {
    let finish!: (response: Response) => void;
    vi.spyOn(globalThis, "fetch").mockImplementation((_url, request) =>
      request?.method === "DELETE"
        ? new Promise<Response>((resolve) => (finish = resolve))
        : Promise.resolve(json({ items: [record], total: 1, limit: 100, offset: 0 })),
    );
    const onclose = vi.fn();
    render(SavedQueriesDrawer, {
      props: {
        session: "session",
        initialQuery: parseQuery('{"text":"same"}'),
        onload: vi.fn(),
        onclose,
        onauthfailure: vi.fn(),
      },
      context: page ? new Map([[drawerPage, true]]) : undefined,
    });
    const escape = () => fireEvent.keyDown(document.body, { key: "Escape" });
    const ask = async () =>
      fireEvent.click(await screen.findByRole("button", { name: "Delete Review PDFs" }));
    const question = () => screen.queryByRole("button", { name: "Confirm deletion" });
    await ask();
    await escape();
    expect(question()).toBeNull();
    expect(onclose).not.toHaveBeenCalled();
    await escape();
    expect(onclose).toHaveBeenCalledTimes(page ? 0 : 1);

    // A running deletion keeps its question, as the disabled Cancel does.
    await ask();
    await fireEvent.click(question()!);
    await escape();
    expect(question()).toBeTruthy();
    finish(Response.json({ code: "stale_revision", detail: "stale" }, { status: 412 }));
  },
);
