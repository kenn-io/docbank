import { afterEach, expect, it, vi } from "vite-plus/test";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/svelte";
import SettingsPage from "./SettingsPage.svelte";
import { settingsSectionFromHash, type SearchByMeaningSetup } from "./settingsOptions.js";

type Handler = (body: Record<string, unknown>, init?: RequestInit) => Response | Promise<Response>;

afterEach(() => {
  cleanup();
  history.replaceState(null, "", "/");
  Reflect.deleteProperty(Element.prototype, "scrollIntoView");
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

const schedule = (fields: Record<string, unknown> = {}) => ({
  effective_interval_seconds: 0,
  effective_keep_last: 0,
  revision: 3,
  ...fields,
});

function serve(routes: Record<string, Handler>) {
  return vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init) => {
    const key = `${init?.method ?? "GET"} ${String(input)}`;
    const handler = routes[key];
    if (!handler) throw new Error(`unexpected ${key}`);
    return handler(init?.body ? JSON.parse(String(init.body)) : {}, init);
  });
}

const localOff = {
  active: false,
  provider: "",
  download_bytes: 290000000,
  restart_required: false,
} as const;
const restartPending = { ...localOff, download_bytes: 0, restart_required: true } as const;

function open(section = "backups", searchByMeaning: Partial<SearchByMeaningSetup> = {}) {
  // The kit's dropdowns observe resizes and scroll their selected option into view.
  vi.stubGlobal(
    "ResizeObserver",
    class {
      observe() {}
      unobserve() {}
      disconnect() {}
    },
  );
  Object.defineProperty(Element.prototype, "scrollIntoView", {
    configurable: true,
    value: vi.fn(),
  });
  history.replaceState(null, "", `/settings#${section}`);
  const props = {
    section: settingsSectionFromHash(`#${section}`),
    session: "synthetic",
    searchByMeaning: { readError: "", pending: false, error: "", ...searchByMeaning },
    onauthfailure: vi.fn(),
    onreadsearchbymeaning: vi.fn(() => vi.fn()),
    onturnonsearchbymeaning: vi.fn(),
  };
  render(SettingsPage, props);
  return props;
}

async function choose(group: string, option: string) {
  const field = await screen.findByRole("group", { name: group });
  await fireEvent.click(within(field).getByRole("combobox"));
  await fireEvent.click(await screen.findByRole("option", { name: option }));
}

it("opens Search by meaning from a direct link and reads its status", async () => {
  const props = open("search-by-meaning", { status: localOff });
  const turnOn = await screen.findByRole("button", { name: "Turn on" });
  await fireEvent.click(turnOn);
  expect(props.onturnonsearchbymeaning).toHaveBeenCalledOnce();
  expect(props.onreadsearchbymeaning).toHaveBeenCalledOnce();
  expect(screen.queryByRole("button", { name: "Restart Docbank" })).toBeNull();
  expect(location.hash).toBe("#search-by-meaning");
});

const offLine = "Downloads 290 MB once, shared by all Kenn apps";

it.each<[string, Partial<SearchByMeaningSetup>, string, boolean]>([
  ["off with the download size", { status: localOff }, offLine, true],
  [
    "off with the server downloaded",
    { status: { ...localOff, download_bytes: 0 } },
    "Already on this computer",
    true,
  ],
  ["off after a failed setup", { status: localOff, error: "Download failed" }, offLine, true],
  ["turning on", { status: localOff, pending: true }, "Turning on", false],
  ["restart required", { status: restartPending }, "Restart required", false],
  [
    "on",
    { status: { ...localOff, active: true, provider: "local", download_bytes: 0 } },
    "On",
    false,
  ],
  [
    "on Ollama",
    { status: { ...localOff, active: true, provider: "ollama", download_bytes: 0 } },
    "On · Ollama",
    false,
  ],
])("shows Search by meaning %s", async (_, setup, text, turnOn) => {
  open("search-by-meaning", setup);
  expect(await screen.findByText(text)).toBeTruthy();
  expect(screen.queryByRole("button", { name: "Turn on" }) !== null).toBe(turnOn);
  expect(screen.queryByRole("button", { name: "Restart Docbank" }) !== null).toBe(
    !!setup.status?.restart_required,
  );
  expect(screen.queryByRole("alert")?.textContent ?? "").toBe(setup.error ?? "");
  expect(screen.queryByRole("button", { name: "Use built-in instead" })).toBeNull();
});

it("retries a failed Search by meaning status read", async () => {
  const props = open("search-by-meaning", { readError: "Daemon busy" });
  expect((await screen.findByRole("alert")).textContent).toBe("Daemon busy");
  await fireEvent.click(screen.getByRole("button", { name: "Try again" }));
  expect(props.onreadsearchbymeaning).toHaveBeenCalledTimes(2);
});

it("opens Protected folders from a direct link", async () => {
  serve({ "GET /api/v1/audit/status": () => Response.json({ enabled: false, scopes: [] }) });
  open("protected-folders");
  expect(await screen.findByText("No folders are protected")).toBeTruthy();
  expect(screen.queryByRole("dialog")).toBeNull();
  expect(location.hash).toBe("#protected-folders");
  const nav = screen.getByRole("navigation", { name: "Settings" });
  const selected = within(nav).getByRole("button", { name: "Protected folders" });
  expect(vi.mocked(selected.scrollIntoView).mock.contexts).toContain(selected);
});

it("restarts Docbank when Search by meaning needs it", async () => {
  const fetch = serve({
    "POST /api/v1/settings/restart": () =>
      Response.json({ progress_url: "http://127.0.0.1:1/cap/" }, { status: 202 }),
  });
  open("search-by-meaning", { status: restartPending });
  expect(await screen.findByText("Restart required")).toBeTruthy();
  expect(screen.queryByText(/daemon restart/)).toBeNull();
  const restart = screen.getByRole("button", { name: "Restart Docbank" });
  await fireEvent.click(restart);
  expect(await screen.findByText("Continuing in a new window")).toBeTruthy();
  expect(restart.hasAttribute("disabled")).toBe(true);
  expect(fetch).toHaveBeenCalledOnce();
});

it("shows the server's remote restart instructions", async () => {
  const detail = "Run docbank daemon restart on the computer running Docbank, then sign in again.";
  serve({
    "POST /api/v1/settings/restart": () =>
      Response.json({ code: "loopback_only", detail }, { status: 403 }),
  });
  open("search-by-meaning", { status: restartPending });
  const restart = await screen.findByRole("button", { name: "Restart Docbank" });
  await fireEvent.click(restart);
  const code = await screen.findByText("docbank daemon restart", { selector: "code" });
  expect(code.closest("[role=status]")?.textContent).toBe(detail);
  expect(screen.queryByRole("button", { name: "Restart Docbank" })).toBeNull();
  expect(screen.queryByRole("alert")).toBeNull();
});

it("does not repeat the section heading in the restart required row", async () => {
  open("search-by-meaning", { status: restartPending });
  const row = (await screen.findByText("Restart required")).closest(".row");
  expect(row).not.toBeNull();
  expect(within(row as HTMLElement).queryByText("Search by meaning", { exact: true })).toBeNull();
});

it("shows a failed restart and re-reads status when none is pending", async () => {
  let reply = Response.json({ detail: "The new window didn't open." }, { status: 502 });
  serve({ "POST /api/v1/settings/restart": () => reply });
  const props = open("search-by-meaning", { status: restartPending });
  await fireEvent.click(await screen.findByRole("button", { name: "Restart Docbank" }));
  expect((await screen.findByRole("alert")).textContent).toBe("The new window didn't open.");

  reply = Response.json(
    { code: "restart_not_required", detail: "No restart is required." },
    { status: 409 },
  );
  await fireEvent.click(screen.getByRole("button", { name: "Restart Docbank" }));
  await waitFor(() => expect(props.onreadsearchbymeaning).toHaveBeenCalledTimes(2));
  expect(screen.queryByRole("alert")).toBeNull();
});

it("sets up a folder and shows backup status only for that folder", async () => {
  let finish: (response: Response) => void = () => {};
  const fetch = serve({
    "GET /api/v1/settings": () => Response.json({ backup_folder: "", date_search_timezone: "" }),
    "GET /api/v1/backup/schedule": () => Response.json(schedule()),
    "PUT /api/v1/settings": (body) =>
      Response.json({
        backup_folder:
          body.backup_folder === "~/Backups/docbank" ? "/srv/backups/docbank" : body.backup_folder,
        date_search_timezone: "",
      }),
    "POST /api/v1/backup/snapshots": () => new Promise((resolve) => (finish = resolve)),
  });
  open();
  const backUp = await screen.findByRole("button", { name: "Back up now" });
  expect(backUp.hasAttribute("disabled")).toBe(true);
  expect(screen.getByRole("button", { name: "Set up folder" }).hasAttribute("disabled")).toBe(true);

  await fireEvent.input(screen.getByLabelText("Folder"), {
    target: { value: "~/Backups/docbank" },
  });
  await fireEvent.click(screen.getByRole("button", { name: "Set up folder" }));
  await waitFor(() =>
    expect((screen.getByLabelText("Folder") as HTMLInputElement).value).toBe(
      "/srv/backups/docbank",
    ),
  );
  const put = fetch.mock.calls.find(([, init]) => init?.method === "PUT");
  expect(JSON.parse(String(put?.[1]?.body))).toEqual({
    backup_folder: "~/Backups/docbank",
  });

  await fireEvent.click(backUp);
  finish(Response.json({ id: "snap", created_at: "2026-12-01T15:00:00Z", files: 3 }));
  const status = await screen.findByText(/^Backed up /);
  expect(status.textContent).not.toMatch(/files|snap/);
  const post = fetch.mock.calls.find(([, init]) => init?.method === "POST");
  expect(JSON.parse(String(post?.[1]?.body))).toEqual({
    expected_backup_folder: "/srv/backups/docbank",
  });
  const snapshot = () => Response.json({ id: "snap", created_at: "2026-12-01T15:00:00Z" });
  async function setFolder(value: string) {
    await fireEvent.input(screen.getByLabelText("Folder"), {
      target: { value },
    });
    await fireEvent.click(screen.getByRole("button", { name: "Set up folder" }));
    await screen.findByText("Ready for backups");
  }
  await setFolder("/srv/b");
  expect(screen.queryByText(/^Backed up /)).toBeNull();

  await fireEvent.click(screen.getByRole("button", { name: "Back up now" }));
  await setFolder("/srv/c");
  finish(snapshot());
  await screen.findByRole("button", { name: "Back up now" });
  expect(screen.queryByText(/^Backed up /)).toBeNull();
});

it("shows the server's error when the folder changed in another window", async () => {
  const detail = "Backup folder changed. Refresh settings and try again.";
  let current = "/srv/a";
  serve({
    "GET /api/v1/settings": () =>
      Response.json({ backup_folder: "/srv/a", date_search_timezone: "" }),
    "GET /api/v1/backup/schedule": () => Response.json(schedule()),
    "POST /api/v1/backup/snapshots": (body) =>
      body.expected_backup_folder === current
        ? Response.json({ id: "snap", created_at: "2026-12-01T15:00:00Z" })
        : Response.json({ code: "backup_folder_changed", detail }, { status: 409 }),
  });
  open();
  await screen.findByRole("button", { name: "Back up now" });
  current = "/srv/b";
  await fireEvent.click(screen.getByRole("button", { name: "Back up now" }));
  expect((await screen.findByRole("alert")).textContent).toBe(detail);
  expect(screen.queryByText(/^Backed up /)).toBeNull();
});

it("keeps Set up folder enabled for a configured folder and shows the server's error", async () => {
  serve({
    "GET /api/v1/settings": () =>
      Response.json({ backup_folder: "/srv/empty", date_search_timezone: "" }),
    "GET /api/v1/backup/schedule": () => Response.json(schedule()),
    "PUT /api/v1/settings": () =>
      Response.json(
        { code: "backup_repository", detail: "Backup folder must be outside the vault" },
        { status: 422 },
      ),
  });
  open();
  const setUp = await screen.findByRole("button", { name: "Set up folder" });
  expect(setUp.hasAttribute("disabled")).toBe(false);
  await fireEvent.click(setUp);
  expect((await screen.findByRole("alert")).textContent).toBe(
    "Backup folder must be outside the vault",
  );
});

it("keeps 14 scheduled backups when turning on a schedule with none set", async () => {
  const fetch = serve({
    "GET /api/v1/settings": () =>
      Response.json({ backup_folder: "/srv/backups", date_search_timezone: "" }),
    "GET /api/v1/backup/schedule": () => Response.json(schedule()),
    "PUT /api/v1/backup/schedule": (body) =>
      Response.json(
        schedule({
          effective_interval_seconds: body.interval_seconds,
          effective_keep_last: body.keep_last,
          revision: 4,
        }),
      ),
  });
  open();
  const keep = (await screen.findByLabelText("Scheduled backups kept")) as HTMLInputElement;
  expect(keep.value).toBe("");
  expect(keep.placeholder).toBe("14");
  expect(
    screen.getByText(
      "A schedule keeps 14 unless you set another number. Manual backups stay until you delete them.",
    ),
  ).toBeTruthy();
  await choose("Schedule", "Every day");
  await waitFor(() =>
    expect((screen.getByLabelText("Scheduled backups kept") as HTMLInputElement).value).toBe("14"),
  );
  const put = fetch.mock.calls.find(([, init]) => init?.method === "PUT")!;
  expect(JSON.parse(String(put[1]?.body))).toEqual({ interval_seconds: 86400, keep_last: 14 });
  expect(new Headers(put[1]?.headers).get("If-Match")).toBe('"3"');
});

it("reloads the schedule after a change in another window", async () => {
  let revision = 3;
  serve({
    "GET /api/v1/settings": () =>
      Response.json({ backup_folder: "/srv/backups", date_search_timezone: "" }),
    "GET /api/v1/backup/schedule": () =>
      Response.json(schedule({ effective_interval_seconds: revision === 3 ? 0 : 7200, revision })),
    "PUT /api/v1/backup/schedule": () => {
      revision = 5;
      return Response.json({ code: "stale_revision", detail: "stale" }, { status: 412 });
    },
  });
  open();
  await choose("Schedule", "Every hour");
  expect(await screen.findByText("Changed in another window.")).toBeTruthy();
  await waitFor(() =>
    expect(
      within(screen.getByRole("group", { name: "Schedule" })).getByRole("combobox").textContent,
    ).toContain("Every 2 hours"),
  );
});

function serveZone(current: string) {
  return serve({
    "GET /api/v1/settings": () =>
      Response.json({ backup_folder: "", date_search_timezone: current }),
    "PUT /api/v1/settings": (body) =>
      Response.json({ backup_folder: "", date_search_timezone: body.date_search_timezone }),
  });
}

async function findZone(trigger: string, query: string) {
  await fireEvent.click(await screen.findByRole("button", { name: `Time zone: ${trigger}` }));
  await fireEvent.input(screen.getByRole("combobox", { name: "Time zone" }), {
    target: { value: query },
  });
}

async function savedZone(fetch: ReturnType<typeof serve>) {
  await waitFor(() =>
    expect(fetch.mock.calls.some(([, init]) => init?.method === "PUT")).toBe(true),
  );
  const put = fetch.mock.calls.find(([, init]) => init?.method === "PUT")!;
  return JSON.parse(String(put[1]?.body));
}

it.each([
  ["", "UTC", "new_york", "America/New York", "America/New_York"],
  ["Pacific/Chatham", "Pacific/Chatham", "utc", "UTC", ""],
  ["US/Pacific", "US/Pacific", "us/pac", "US/Pacific", "US/Pacific"],
])("finds and saves a zone from %s", async (current, trigger, query, pick, saved) => {
  const fetch = serveZone(current);
  open("date-search");
  await findZone(trigger, query);
  if (query === "new_york") {
    expect(screen.getAllByRole("option").map((option) => option.textContent?.trim())).toEqual([
      pick,
    ]);
    await fireEvent.input(screen.getByRole("combobox", { name: "Time zone" }), {
      target: { value: "new york" },
    });
    await fireEvent.keyDown(screen.getByRole("combobox", { name: "Time zone" }), { key: "Enter" });
  } else {
    await fireEvent.mouseDown(screen.getByRole("option", { name: pick }));
  }
  expect(await savedZone(fetch)).toEqual({ date_search_timezone: saved });
  expect(await screen.findByRole("button", { name: `Time zone: ${pick}` })).toBeTruthy();
});

it("saves the photo display and Hidden photos stay unlocked for", async () => {
  let revision = 2;
  const fetch = serve({
    "GET /api/v1/photos/settings": () => Response.json({ burst_gap_seconds: 3, revision }),
    "PUT /api/v1/photos/settings": (body) => {
      revision += 1;
      return Response.json({
        burst_gap_seconds: 3,
        revision,
        preference: body.preference ?? null,
        hidden_unlock_lifetime_seconds: body.hidden_unlock_lifetime_seconds ?? null,
      });
    },
  });
  open("photos");
  await fireEvent.click(await screen.findByRole("radio", { name: "RAW" }));
  await waitFor(() =>
    expect(screen.getByRole("radio", { name: "RAW" }).getAttribute("aria-checked")).toBe("true"),
  );
  await choose("Hidden photos stay unlocked for", "15 minutes");
  await waitFor(() =>
    expect(fetch.mock.calls.filter(([, i]) => i?.method === "PUT")).toHaveLength(2),
  );
  const puts = fetch.mock.calls.filter(([, init]) => init?.method === "PUT");
  expect(JSON.parse(String(puts[0][1]?.body))).toEqual({ preference: "raw" });
  expect(new Headers(puts[0][1]?.headers).get("If-Match")).toBe('"2"');
  expect(JSON.parse(String(puts[1][1]?.body))).toEqual({ hidden_unlock_lifetime_seconds: 900 });
  expect(new Headers(puts[1][1]?.headers).get("If-Match")).toBe('"3"');
});

it("keeps other sections usable when one fails to load", async () => {
  let failing = true;
  serve({
    "GET /api/v1/settings": () => Response.json({ backup_folder: "", date_search_timezone: "" }),
    "GET /api/v1/backup/schedule": () =>
      failing
        ? Response.json({ detail: "Schedule unavailable" }, { status: 500 })
        : Response.json(schedule()),
    "GET /api/v1/photos/settings": () => Response.json({ burst_gap_seconds: 3, revision: 1 }),
  });
  open();
  expect((await screen.findByRole("alert")).textContent).toBe("Schedule unavailable");
  await fireEvent.click(screen.getByRole("button", { name: "Photos" }));
  expect(await screen.findByRole("radio", { name: "Automatic" })).toBeTruthy();
  expect(location.hash).toBe("#photos");
  await fireEvent.click(screen.getByRole("button", { name: "Backups" }));
  failing = false;
  await fireEvent.click(await screen.findByRole("button", { name: "Try again" }));
  expect(await screen.findByRole("button", { name: "Back up now" })).toBeTruthy();
});

it("puts the folder hint between the folder path and Set up folder", async () => {
  serve({
    "GET /api/v1/settings": () => Response.json({ backup_folder: "", date_search_timezone: "" }),
    "GET /api/v1/backup/schedule": () => Response.json(schedule()),
  });
  open();
  const input = await screen.findByLabelText("Folder");
  const hint = screen.getByText("On the computer running Docbank");
  const button = screen.getByRole("button", { name: "Set up folder" });
  expect(input.compareDocumentPosition(hint) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
  expect(hint.compareDocumentPosition(button) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
  // The hint takes a whole line of the row, so the button wraps below it at any width.
  expect(hint.parentElement).toBe(input.closest("form"));
});

it("fades only a clipped category at the scrolled strip's start edge", async () => {
  serve({ "GET /api/v1/audit/status": () => Response.json({ enabled: false, scopes: [] }) });
  open("protected-folders");
  const nav = screen.getByRole("navigation", { name: "Settings" });
  const rects: Record<string, [number, number]> = {
    Backups: [-150, -44],
    "Date search": [-40, 50],
    Photos: [54, 140],
    "Search by meaning": [144, 300],
    "Protected folders": [304, 460],
  };
  const rect = (left: number, right: number) =>
    ({ left, right, x: left, width: right - left }) as DOMRect;
  vi.spyOn(Element.prototype, "getBoundingClientRect").mockImplementation(function (this: Element) {
    if (this === nav) return rect(0, 360);
    const [left, right] = rects[this.textContent?.trim() ?? ""] ?? [0, 0];
    return rect(left, right);
  });
  nav.dispatchEvent(new Event("scroll"));
  const fadeStart = () => parseFloat(nav.style.getPropertyValue("--fade-start"));
  // The fade reaches past the cut "Date search" label but stops before "Photos".
  await waitFor(() => expect(fadeStart()).toBeGreaterThanOrEqual(50));
  expect(fadeStart()).toBeLessThanOrEqual(54);

  // With "Photos" whole at the edge, nothing past the edge is faded.
  Object.assign(rects, { "Date search": [-90, -4], Photos: [0, 86] });
  nav.dispatchEvent(new Event("scroll"));
  await waitFor(() => expect(nav.style.getPropertyValue("--fade-start")).toBe(""));
});

it("keeps a whole category beside the scrolled strip's start edge at full contrast", async () => {
  serve({ "GET /api/v1/audit/status": () => Response.json({ enabled: false, scopes: [] }) });
  open("protected-folders");
  const nav = screen.getByRole("navigation", { name: "Settings" });
  // The narrow strip's start padding, which jsdom doesn't take from the stylesheet.
  nav.style.paddingLeft = "12px";
  const rects: Record<string, [number, number]> = {
    "Date search": [-82, 3],
    Photos: [5, 59],
    "Search by meaning": [61, 190],
    "Protected folders": [192, 316],
  };
  vi.spyOn(Element.prototype, "getBoundingClientRect").mockImplementation(function (this: Element) {
    const [left, right] =
      this === nav ? [0, 390] : (rects[this.textContent?.trim() ?? ""] ?? [0, 0]);
    return { left, right, x: left, width: right - left } as DOMRect;
  });
  nav.dispatchEvent(new Event("scroll"));
  // Only the sliver of "Date search" past the edge fades; "Photos" starts after it.
  await waitFor(() => expect(nav.style.getPropertyValue("--fade-start")).toBe("3px"));
});

it("drops the end fade once the strip is scrolled to its end", async () => {
  serve({ "GET /api/v1/audit/status": () => Response.json({ enabled: false, scopes: [] }) });
  open("protected-folders");
  const nav = screen.getByRole("navigation", { name: "Settings" });
  let scrollLeft = 105;
  Object.defineProperties(nav, {
    scrollLeft: { configurable: true, get: () => scrollLeft },
    scrollWidth: { configurable: true, get: () => 495 },
    clientWidth: { configurable: true, get: () => 390 },
  });
  nav.dispatchEvent(new Event("scroll"));
  // Nothing follows the last category, so it keeps full contrast at the end.
  await waitFor(() => expect(nav.style.getPropertyValue("--fade-end")).toBe("0px"));

  // With categories still to the right, the default end fade hints at them.
  scrollLeft = 0;
  nav.dispatchEvent(new Event("scroll"));
  await waitFor(() => expect(nav.style.getPropertyValue("--fade-end")).toBe(""));
});
