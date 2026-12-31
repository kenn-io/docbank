import { afterEach, expect, it, vi } from "vite-plus/test";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/svelte";
import { tick } from "svelte";
import SettingsPage from "./SettingsPage.svelte";
import { DocbankRestart } from "./docbankRestart.svelte.js";
import {
  settingsSectionFromHash,
  type SearchByMeaningSetup,
  type TagChoices,
} from "./settingsOptions.js";

type Handler = (body: Record<string, unknown>, init?: RequestInit) => Response | Promise<Response>;

afterEach(() => {
  cleanup();
  localStorage.clear();
  history.replaceState(null, "", "/");
  Reflect.deleteProperty(Element.prototype, "scrollIntoView");
  vi.unstubAllGlobals();
  vi.useRealTimers();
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
    // Watched folders also reads the job list; a test without watch jobs need not say so.
    const handler =
      routes[key] ??
      (key === "GET /api/v1/jobs" ? () => Response.json({ items: [], lanes: [] }) : undefined);
    if (!handler) throw new Error(`unexpected ${key}`);
    return handler(
      init?.body ? (JSON.parse(String(init.body)) as Record<string, unknown>) : {},
      init,
    );
  });
}

const localOff = {
  active: false,
  provider: "",
  download_bytes: 290000000,
  restart_required: false,
} as const;
const restartPending = { ...localOff, download_bytes: 0, restart_required: true } as const;

function open(
  section = "backups",
  searchByMeaning: Partial<SearchByMeaningSetup> = {},
  tags: Partial<TagChoices> = {},
) {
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
  const onauthfailure = vi.fn();
  const props = {
    section: settingsSectionFromHash(`#${section}`),
    session: "synthetic",
    tags: {
      items: [],
      listed: 0,
      total: 0,
      loading: false,
      error: "",
      onload: vi.fn(async () => {}),
      onloadmore: vi.fn(async () => {}),
      oncreated: vi.fn(),
      ...tags,
    },
    searchByMeaning: {
      reading: false,
      readError: "",
      pending: false,
      error: "",
      ...searchByMeaning,
    },
    restart: new DocbankRestart(
      (globalThis as { __KENN_EMBEDDED_KENN_LINKS__?: unknown }).__KENN_EMBEDDED_KENN_LINKS__ ===
        true,
      () => "synthetic",
      onauthfailure,
    ),
    onauthfailure,
    onreadsearchbymeaning: vi.fn(() => vi.fn()),
    onturnonsearchbymeaning: vi.fn(),
    onturnoffsearchbymeaning: vi.fn(),
  };
  render(SettingsPage, props);
  return props;
}

async function choose(group: string, option: string) {
  const field = await screen.findByRole("group", { name: group });
  await fireEvent.click(within(field).getByRole("combobox"));
  await fireEvent.click(await screen.findByRole("option", { name: option }));
}

const offLine = "Downloads 290 MB once, shared by all Kenn apps. Turning it on restarts Docbank";

it.each<
  [
    string,
    Partial<SearchByMeaningSetup>,
    string,
    boolean,
    boolean,
    ((props: ReturnType<typeof open>) => Promise<void>)?,
  ]
>([
  [
    "off with the download size",
    { status: localOff },
    offLine,
    true,
    false,
    async (props) => {
      await fireEvent.click(screen.getByRole("button", { name: "Turn on" }));
      expect(props.onturnonsearchbymeaning).toHaveBeenCalledOnce();
    },
  ],
  [
    "off with the server downloaded",
    { status: { ...localOff, download_bytes: 0 } },
    "Already on this computer. Turning it on restarts Docbank",
    true,
    false,
  ],
  [
    "off after a failed setup",
    { status: localOff, error: "Download failed" },
    offLine,
    true,
    false,
  ],
  [
    "off after a failed setup of a chosen provider",
    { status: { ...localOff, state: "failed", download_bytes: 0 } },
    "Setup failed",
    true,
    true,
    async () => {
      expect(screen.getByText("Turning it on restarts Docbank")).toBeTruthy();
    },
  ],
  [
    "turned off with a configured provider",
    {
      status: {
        ...localOff,
        state: "off",
        reason: "turned_off",
        provider: "configured",
        download_bytes: 0,
      },
    },
    "No download needed. Turning it on restarts Docbank",
    true,
    false,
  ],
  ["status reading", { status: localOff, reading: true }, "Reading search status…", false, false],
  ["turning on", { status: localOff, pending: true }, "Turning on", false, false],
  [
    "restart required",
    { status: restartPending },
    "Restart required",
    false,
    false,
    async () => {
      const row = screen.getByText("Restart required").closest(".row");
      expect(row).not.toBeNull();
      expect(
        within(row as HTMLElement).queryByText("Search by meaning", { exact: true }),
      ).toBeNull();
    },
  ],
  [
    "on",
    { status: { ...localOff, active: true, provider: "local", download_bytes: 0 } },
    "On",
    false,
    true,
    async (props) => {
      expect(screen.getByText("Turning it off restarts Docbank")).toBeTruthy();
      await fireEvent.click(screen.getByRole("button", { name: "Turn off" }));
      expect(props.onturnoffsearchbymeaning).toHaveBeenCalledOnce();
    },
  ],
  [
    "turning off",
    {
      status: { ...localOff, active: true, provider: "local", download_bytes: 0 },
      turningOff: true,
    },
    "On",
    false,
    true,
    async () => {
      expect(screen.getByRole("button", { name: "Turn off" }).getAttribute("aria-busy")).toBe(
        "true",
      );
    },
  ],
  [
    "on Ollama",
    { status: { ...localOff, active: true, provider: "ollama", download_bytes: 0 } },
    "On · Ollama",
    false,
    true,
  ],
  [
    "on a server",
    {
      status: {
        ...localOff,
        active: true,
        provider: "configured",
        server: "embed.example.test:4600",
        download_bytes: 0,
      },
    },
    "On · embed.example.test:4600",
    false,
    true,
  ],
  [
    "as rebuilding",
    { status: { ...localOff, active: true, provider: "local", rebuilding: true } },
    "Rebuilding",
    false,
    true,
    async () => {
      expect(screen.getByText("Keyword search works meanwhile")).toBeTruthy();
      expect(screen.queryByText("On")).toBeNull();
    },
  ],
])("shows Search by meaning %s", async (_name, setup, text, turnOn, turnOff, check) => {
  const props = open("search-by-meaning", setup);
  expect(await screen.findByText(text)).toBeTruthy();
  expect(screen.queryByRole("button", { name: "Turn on" }) !== null).toBe(turnOn);
  expect(screen.queryByRole("button", { name: "Turn off" }) !== null).toBe(turnOff);
  expect(screen.queryByRole("button", { name: "Restart Docbank" }) !== null).toBe(
    !!setup.status?.restart_required,
  );
  expect(screen.queryByRole("alert")?.textContent ?? "").toBe(setup.error ?? "");
  await check?.(props);
});

it("retries a failed Search by meaning status read", async () => {
  const props = open("search-by-meaning", { status: localOff, readError: "Daemon busy" });
  expect((await screen.findByRole("alert")).textContent).toBe("Daemon busy");
  expect(screen.queryByRole("button", { name: "Turn on" })).toBeNull();
  await fireEvent.click(screen.getByRole("button", { name: "Try again" }));
  expect(props.onreadsearchbymeaning).toHaveBeenCalledTimes(2);
});

it("renders Protected folders and scrolls its category into view", async () => {
  serve({ "GET /api/v1/audit/status": () => Response.json({ enabled: false, scopes: [] }) });
  open("protected-folders");
  expect(await screen.findByText("No folders are protected")).toBeTruthy();
  const nav = screen.getByRole("navigation", { name: "Settings" });
  const selected = within(nav).getByRole("button", { name: "Protected folders" });
  expect(vi.mocked(selected.scrollIntoView).mock.contexts).toContain(selected);
  expect(selected.scrollIntoView).toHaveBeenCalledWith({ block: "nearest", inline: "nearest" });
  expect(screen.queryByRole("dialog")).toBeNull();
  expect(location.hash).toBe("#protected-folders");
});

it.each([
  [
    "accepted",
    async (props: ReturnType<typeof open>, restart: HTMLElement) => {
      expect(screen.queryByText(/daemon restart/)).toBeNull();
      vi.useFakeTimers();
      await fireEvent.click(restart);
      await vi.advanceTimersByTimeAsync(0);
      expect(screen.getByText("Continuing in a new window")).toBeTruthy();
      expect(screen.getByText("Restarting")).toBeTruthy();
      expect(screen.queryByRole("button", { name: "Restart Docbank" })).toBeNull();
      await vi.advanceTimersByTimeAsync(15_000);
      await tick();
      expect(screen.queryByText("Continuing in a new window")).toBeNull();
      expect(screen.getByRole("status").textContent?.trim()).toBe(
        "If a new window didn't open, run docbank web.",
      );
      expect(screen.getByRole("button", { name: "Restart Docbank" })).toBeTruthy();
    },
    () => Response.json({ open_window: true }, { status: 202 }),
  ],
  [
    "no restart needed after a restart starts",
    async (props: ReturnType<typeof open>, restart: HTMLElement) => {
      vi.useFakeTimers();
      await fireEvent.click(restart);
      await vi.advanceTimersByTimeAsync(0);
      await props.restart.restart();
      await vi.advanceTimersByTimeAsync(15_000);
      await tick();
      expect(screen.queryByText("Continuing in a new window")).toBeNull();
      expect(screen.queryByRole("alert")).toBeNull();
      expect(screen.getByRole("button", { name: "Restart Docbank" })).toBeTruthy();
    },
    (() => {
      let calls = 0;
      return () =>
        ++calls === 1
          ? Response.json({ open_window: true }, { status: 202 })
          : Response.json({ code: "restart_not_required", detail: "No restart." }, { status: 409 });
    })(),
  ],
  [
    "no window",
    async (_props: ReturnType<typeof open>, restart: HTMLElement) => {
      vi.useFakeTimers();
      await fireEvent.click(restart);
      await vi.advanceTimersByTimeAsync(0);
      expect(screen.getByText("Reload this page and sign in again.")).toBeTruthy();
      await vi.advanceTimersByTimeAsync(15_000);
      await tick();
      expect(screen.getByRole("status").textContent?.trim()).toBe(
        "If Docbank isn't back yet, wait a moment, then reload this page.",
      );
    },
    () => Response.json({ open_window: false }, { status: 202 }),
  ],
  [
    "launch failure",
    async (_props: ReturnType<typeof open>, restart: HTMLElement) => {
      await fireEvent.click(restart);
      expect((await screen.findByRole("alert")).textContent).toBe("Failed to launch restart.");
    },
    () =>
      Response.json(
        { code: "restart_launch_failed", detail: "Failed to launch restart." },
        { status: 502 },
      ),
  ],
] as const)("handles restart reply: %s", async (_name, check, reply) => {
  const fetch = serve({ "POST /api/v1/settings/restart": reply });
  const props = open("search-by-meaning", { status: restartPending });
  const restart = await screen.findByRole("button", { name: "Restart Docbank" });
  await check(props, restart);
  const post = fetch.mock.calls.find(([, init]) => init?.method === "POST")!;
  expect(post[1]?.body).toBe('{"open_window":true}');
});

it.each([
  ["search by meaning", "search-by-meaning", { status: restartPending }],
  ["watched folders", "watched-folders", {}],
] as const)("restarts %s in a host app without a new window", async (_name, section, setup) => {
  vi.stubGlobal("__KENN_EMBEDDED_KENN_LINKS__", true);
  const fetch = serve({
    "GET /api/v1/settings/watches": () =>
      Response.json({ items: [], revision: "empty", restart_required: true }),
    "POST /api/v1/settings/restart": () => Response.json({ open_window: false }, { status: 202 }),
  });
  open(section, setup);
  const restart = await screen.findByRole("button", { name: "Restart Docbank" });
  vi.useFakeTimers();
  await fireEvent.click(restart);
  await vi.advanceTimersByTimeAsync(0);
  expect(screen.getByRole("status").textContent?.trim()).toBe("Docbank is restarting");
  if (section === "search-by-meaning") {
    expect(screen.getByText("Restarting")).toBeTruthy();
    expect(screen.queryByRole("button", { name: "Restart Docbank" })).toBeNull();
  } else expect(restart.hasAttribute("disabled")).toBe(true);
  await vi.advanceTimersByTimeAsync(15_000);
  await tick();
  expect(screen.getByRole("alert").textContent).toBe(
    "Docbank is taking longer than usual to restart.",
  );
  const post = fetch.mock.calls.find(([, init]) => init?.method === "POST")!;
  expect(post[1]?.body).toBe('{"open_window":false}');
});

it("keeps the next folder typed while setup is pending", async () => {
  let finish: (response: Response) => void = () => {};
  serve({
    "GET /api/v1/settings": () => Response.json({ backup_folder: "", date_search_timezone: "" }),
    "GET /api/v1/backup/schedule": () => Response.json(schedule()),
    "PUT /api/v1/settings": () => new Promise((resolve) => (finish = resolve)),
  });
  open();
  const folder = (await screen.findByLabelText("Folder")) as HTMLInputElement;
  await fireEvent.input(folder, { target: { value: "/srv/a" } });
  await fireEvent.click(screen.getByRole("button", { name: "Set up folder" }));
  await fireEvent.input(folder, { target: { value: "/srv/b" } });
  finish(Response.json({ backup_folder: "/srv/a", date_search_timezone: "" }));
  await waitFor(() =>
    expect(screen.getByRole("button", { name: "Set up folder" }).hasAttribute("disabled")).toBe(
      false,
    ),
  );
  expect(folder.value).toBe("/srv/b");
  expect(screen.queryByText("Ready for backups")).toBeNull();
});

it("resolves a folder when setting it up", async () => {
  const fetch = serve({
    "GET /api/v1/settings": () => Response.json({ backup_folder: "", date_search_timezone: "" }),
    "GET /api/v1/backup/schedule": () => Response.json(schedule()),
    "PUT /api/v1/settings": (body) =>
      Response.json({
        backup_folder:
          body.backup_folder === "~/Backups/docbank" ? "/srv/backups/docbank" : body.backup_folder,
        date_search_timezone: "",
      }),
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
});

it("clears completed backup status when the configured folder changes", async () => {
  let finish: (response: Response) => void = () => {};
  const fetch = serve({
    "GET /api/v1/settings": () =>
      Response.json({ backup_folder: "/srv/a", date_search_timezone: "" }),
    "GET /api/v1/backup/schedule": () => Response.json(schedule()),
    "PUT /api/v1/settings": (body) =>
      Response.json({ backup_folder: body.backup_folder, date_search_timezone: "" }),
    "POST /api/v1/backup/snapshots": () => new Promise((resolve) => (finish = resolve)),
  });
  open();
  await screen.findByRole("button", { name: "Back up now" });
  await fireEvent.click(screen.getByRole("button", { name: "Back up now" }));
  finish(Response.json({ id: "snap", created_at: "2026-12-01T15:00:00Z", files: 3 }));
  const status = await screen.findByText(/^Backed up /);
  expect(status.textContent).not.toMatch(/files|snap/);
  const post = fetch.mock.calls.find(([, init]) => init?.method === "POST");
  expect(JSON.parse(String(post?.[1]?.body))).toEqual({
    expected_backup_folder: "/srv/a",
  });
  async function setFolder(value: string) {
    await fireEvent.input(screen.getByLabelText("Folder"), {
      target: { value },
    });
    await fireEvent.click(screen.getByRole("button", { name: "Set up folder" }));
    await screen.findByText("Ready for backups");
  }
  await setFolder("/srv/b");
  expect(screen.queryByText(/^Backed up /)).toBeNull();
});

it("names the configured folder beside Back up now while another is being typed", async () => {
  serve({
    "GET /api/v1/settings": () =>
      Response.json({ backup_folder: "/srv/a", date_search_timezone: "" }),
    "GET /api/v1/backup/schedule": () => Response.json(schedule()),
    "POST /api/v1/backup/snapshots": () =>
      Response.json({ id: "snap", created_at: "2026-12-01T15:00:00Z", files: 3 }),
  });
  open();
  await screen.findByRole("button", { name: "Back up now" });
  expect(screen.getByText("Backs up to /srv/a")).toBeTruthy();
  await fireEvent.input(screen.getByLabelText("Folder"), { target: { value: "/srv/b" } });
  expect(screen.getByText("Backs up to /srv/a until you set up the new folder")).toBeTruthy();
  await fireEvent.click(screen.getByRole("button", { name: "Back up now" }));
  expect((await screen.findByText(/^Backed up /)).textContent).toMatch(/ to \/srv\/a$/);
});

it.each([
  ["result", 200, { id: "snap", created_at: "2026-12-01T15:00:00Z" }],
  ["error", 500, { detail: "Repository unavailable" }],
])("discards an in-flight backup %s after the folder changes", async (_kind, status, body) => {
  let finish: (response: Response) => void = () => {};
  serve({
    "GET /api/v1/settings": () =>
      Response.json({ backup_folder: "/srv/a", date_search_timezone: "" }),
    "GET /api/v1/backup/schedule": () => Response.json(schedule()),
    "PUT /api/v1/settings": (body) =>
      Response.json({ backup_folder: body.backup_folder, date_search_timezone: "" }),
    "POST /api/v1/backup/snapshots": () => new Promise((resolve) => (finish = resolve)),
  });
  open();
  await screen.findByRole("button", { name: "Back up now" });
  await fireEvent.click(screen.getByRole("button", { name: "Back up now" }));
  async function setFolder(value: string) {
    await fireEvent.input(screen.getByLabelText("Folder"), {
      target: { value },
    });
    await fireEvent.click(screen.getByRole("button", { name: "Set up folder" }));
    await screen.findByText("Ready for backups");
  }
  await setFolder("/srv/b");
  finish(Response.json(body, { status }));
  // The button drops its busy label once the answer has been handled.
  await screen.findByRole("button", { name: "Back up now" });
  expect(screen.queryByText(/^Backed up /)).toBeNull();
  expect(screen.queryByRole("alert")).toBeNull();
});

it("keeps Set up folder enabled for a configured folder and shows the server's error", async () => {
  serve({
    "GET /api/v1/settings": () =>
      Response.json({ backup_folder: "/srv/empty", date_search_timezone: "" }),
    "GET /api/v1/backup/schedule": () => Response.json(schedule()),
    "PUT /api/v1/settings": () =>
      Response.json(
        {
          code: "backup_repository",
          detail: "Choose an empty folder or an existing backup repository",
        },
        { status: 422 },
      ),
  });
  open();
  const setUp = await screen.findByRole("button", { name: "Set up folder" });
  expect(setUp.hasAttribute("disabled")).toBe(false);
  await fireEvent.click(setUp);
  expect((await screen.findByRole("alert")).textContent).toBe(
    "Choose an empty folder or an existing backup repository",
  );
});

it("shows a conflict when the backup folder changed", async () => {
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
      Response.json(
        schedule({
          effective_interval_seconds: revision === 3 ? 0 : 7200,
          effective_keep_last: revision === 3 ? 0 : 14,
          revision,
        }),
      ),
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
  return JSON.parse(String(put[1]?.body)) as Record<string, unknown>;
}

it.each([
  [
    "",
    "UTC",
    "new_york",
    "America/New York",
    "America/New_York",
    async (pick: string) => {
      expect(screen.getAllByRole("option").map((option) => option.textContent?.trim())).toEqual([
        pick,
      ]);
      await fireEvent.input(screen.getByRole("combobox", { name: "Time zone" }), {
        target: { value: "new york" },
      });
      await fireEvent.keyDown(screen.getByRole("combobox", { name: "Time zone" }), {
        key: "Enter",
      });
    },
  ],
  [
    "Pacific/Chatham",
    "Pacific/Chatham",
    "utc",
    "UTC",
    "",
    async (pick: string) => {
      await fireEvent.mouseDown(screen.getByRole("option", { name: pick }));
    },
  ],
  [
    "US/Pacific",
    "US/Pacific",
    "us/pac",
    "US/Pacific",
    "US/Pacific",
    async (pick: string) => {
      await fireEvent.mouseDown(screen.getByRole("option", { name: pick }));
    },
  ],
])("finds and saves a zone from %s", async (current, trigger, query, pick, saved, select) => {
  const fetch = serveZone(current);
  open("date-search");
  await findZone(trigger, query);
  await select(pick);
  expect(await savedZone(fetch)).toEqual({ date_search_timezone: saved });
  expect(await screen.findByRole("button", { name: `Time zone: ${pick}` })).toBeTruthy();
});

it("saves the photo display and Hidden photos stay unlocked for", async () => {
  let revision = 2;
  let preference: unknown = null;
  const fetch = serve({
    "GET /api/v1/settings": () => Response.json(windowSettings()),
    "GET /api/v1/photos/settings": () => Response.json({ burst_gap_seconds: 3, revision }),
    "PUT /api/v1/photos/settings": (body) => {
      revision += 1;
      preference = body.preference ?? preference;
      return Response.json({
        burst_gap_seconds: 3,
        revision,
        preference,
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

const windowSettings = (fields: Record<string, unknown> = {}) => ({
  backup_folder: "",
  date_search_timezone: "",
  map_provider: "off",
  map_restart_required: false,
  ...fields,
});

it("saves a Geoapify key for maps and asks for a restart", async () => {
  let current = windowSettings();
  serve({
    "GET /api/v1/settings": () => Response.json(current),
    "GET /api/v1/photos/settings": () => Response.json({ burst_gap_seconds: 3, revision: 1 }),
    "PUT /api/v1/settings": (body) => {
      expect(body).toEqual({ map_provider: "geoapify", map_key: "synthetic-key" });
      current = windowSettings({ map_provider: "geoapify", map_restart_required: true });
      return Response.json(current);
    },
  });
  const privacy = "The map provider receives Docbank's IP address and viewed map areas.";
  open("photos");
  await screen.findByRole("combobox", { name: "Maps: Off" });
  // With maps off, nothing is sent to a provider.
  expect(screen.queryByText(privacy)).toBeNull();
  expect(screen.queryByLabelText("API key")).toBeNull();
  await choose("Maps", "Geoapify");
  expect(screen.getByText(privacy)).toBeTruthy();
  // The key sits under the provider it belongs to, named by a label that stays once it's filled.
  expect(
    within(screen.getByRole("group", { name: "Maps" })).getByLabelText("API key"),
  ).toBeTruthy();
  const save = screen.getByRole("button", { name: "Save" });
  expect(save).toHaveProperty("disabled", true);
  expect(screen.getByRole("link", { name: "Get a key" }).getAttribute("href")).toBe(
    "https://myprojects.geoapify.com/",
  );
  await fireEvent.input(screen.getByLabelText("API key"), {
    target: { value: " synthetic-key " },
  });
  await fireEvent.click(save);
  await screen.findByText("Restart required");
  const key = screen.getByLabelText("API key");
  expect(key).toHaveProperty("value", "");
  expect(key.getAttribute("placeholder")).toBe("Saved; type to replace");
  expect(screen.getByText("Key saved")).toBeTruthy();
  expect(await screen.findByRole("button", { name: "Save" })).toHaveProperty("disabled", true);
  expect(screen.getByRole("button", { name: "Restart Docbank" })).toBeTruthy();
});

it("offers USGS over a custom map without a key and shows the server's refusal", async () => {
  serve({
    "GET /api/v1/settings": () => Response.json(windowSettings({ map_provider: "custom" })),
    "GET /api/v1/photos/settings": () => Response.json({ burst_gap_seconds: 3, revision: 1 }),
    "PUT /api/v1/settings": (body) => {
      expect(body).toEqual({ map_provider: "usgs" });
      return Response.json(
        { detail: "maps can only be changed on Docbank's computer" },
        { status: 403 },
      );
    },
  });
  open("photos");
  expect(await screen.findByRole("combobox", { name: "Maps: Custom (config.toml)" })).toBeTruthy();
  expect(screen.queryByRole("button", { name: "Save" })).toBeNull();
  expect(screen.queryByText(/replaces the custom map address/)).toBeNull();
  await choose("Maps", "USGS (US only)");
  expect(screen.getByText(/replaces the custom map address/)).toBeTruthy();
  expect(screen.queryByLabelText("API key")).toBeNull();
  await fireEvent.click(screen.getByRole("button", { name: "Save" }));
  expect((await screen.findByRole("alert")).textContent).toBe(
    "maps can only be changed on Docbank's computer",
  );
});

it("replaces the Maps controls when config.toml can't be read", async () => {
  const { map_provider: _, ...unreadable } = windowSettings();
  serve({
    "GET /api/v1/settings": () => Response.json(unreadable),
    "GET /api/v1/photos/settings": () => Response.json({ burst_gap_seconds: 3, revision: 1 }),
  });
  open("photos");
  expect((await screen.findByRole("alert")).textContent?.trim()).toBe(
    "Docbank couldn't read config.toml. Fix the file, then reopen Settings.",
  );
  expect(screen.getByText("Hidden photos stay unlocked for")).toBeTruthy();
  expect(screen.queryByRole("combobox", { name: /^Maps/ })).toBeNull();
  expect(screen.queryByText("Restart required")).toBeNull();
});

it("keeps photo display usable when Maps fails to load, and Maps usable when display fails", async () => {
  let failing = "/api/v1/settings";
  serve({
    "GET /api/v1/settings": () =>
      failing === "/api/v1/settings"
        ? Response.json({ detail: "Settings unavailable" }, { status: 500 })
        : Response.json(windowSettings()),
    "GET /api/v1/photos/settings": () =>
      failing === "/api/v1/photos/settings"
        ? Response.json({ detail: "Photo settings unavailable" }, { status: 500 })
        : Response.json({ burst_gap_seconds: 3, revision: 1 }),
  });
  open("photos");
  expect((await screen.findByRole("alert")).textContent).toBe("Settings unavailable");
  expect(screen.getByRole("radio", { name: "Automatic" })).toBeTruthy();
  failing = "/api/v1/photos/settings";
  await fireEvent.click(screen.getByRole("button", { name: "Try again" }));
  expect(await screen.findByRole("combobox", { name: "Maps: Off" })).toBeTruthy();
  expect(screen.queryByRole("alert")).toBeNull();
  cleanup();
  open("photos");
  expect((await screen.findByRole("alert")).textContent).toBe("Photo settings unavailable");
  expect(screen.getByRole("combobox", { name: "Maps: Off" })).toBeTruthy();
  expect(screen.queryByRole("radio", { name: "Automatic" })).toBeNull();
});

it("keeps other sections usable when one fails to load", async () => {
  let failing = true;
  serve({
    "GET /api/v1/settings": () => Response.json(windowSettings()),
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

  Object.assign(rects, { "Date search": [-82, 3], Photos: [5, 59] });
  nav.dispatchEvent(new Event("scroll"));
  await waitFor(() => expect(nav.style.getPropertyValue("--fade-start")).toBe("3px"));

  // With "Photos" whole at the edge, nothing past the edge is faded.
  Object.assign(rects, { "Date search": [-90, -4], Photos: [0, 86] });
  nav.dispatchEvent(new Event("scroll"));
  await waitFor(() => expect(nav.style.getPropertyValue("--fade-start")).toBe(""));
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

it("adds a watched folder and offers a restart", async () => {
  const folder = {
    name: "inbox",
    source: "/imports",
    destination: "/Inbox",
    tags: [],
    exclude: ["private"],
    exclude_patterns: ["*.tmp"],
    default_excludes: false,
  };
  serve({
    "GET /api/v1/settings/watches": () =>
      Response.json({ items: [], revision: "empty", restart_required: false }),
    "POST /api/v1/settings/watches": (body) => {
      expect(body).toEqual(folder);
      return Response.json({ items: [folder], revision: "added", restart_required: true });
    },
  });
  open("watched-folders");
  await fireEvent.click(await screen.findByRole("button", { name: "Add folder" }));
  await fireEvent.input(screen.getByLabelText("Name"), { target: { value: "inbox" } });
  await fireEvent.input(screen.getByLabelText("Source"), { target: { value: "/imports" } });
  await fireEvent.input(screen.getByLabelText("Destination"), { target: { value: "/Inbox" } });
  await fireEvent.input(screen.getByLabelText("Literal exclusions"), {
    target: { value: "private" },
  });
  await fireEvent.input(screen.getByLabelText("Glob exclusions"), { target: { value: "*.tmp" } });
  await fireEvent.click(
    screen.getByRole("checkbox", { name: "Exclude partial and conflict files" }),
  );
  await fireEvent.click(screen.getByRole("button", { name: "Save" }));
  await screen.findByText("Restart required");
  expect(screen.getByText("Exclusions: private, *.tmp")).toBeTruthy();
  expect(screen.getByRole("button", { name: "Restart Docbank" })).toBeTruthy();
});

it("waits for a new tag before saving a watched folder", async () => {
  let finishTag!: (response: Response) => void;
  const tagResponse = new Promise<Response>((resolve) => (finishTag = resolve));
  const save = vi.fn((body) =>
    Response.json({ items: [body], revision: "added", restart_required: true }),
  );
  serve({
    "GET /api/v1/settings/watches": () =>
      Response.json({ items: [], revision: "empty", restart_required: false }),
    "POST /api/v1/tags": () => tagResponse,
    "POST /api/v1/settings/watches": save,
  });
  open("watched-folders");
  await fireEvent.click(await screen.findByRole("button", { name: "Add folder" }));
  await fireEvent.input(screen.getByLabelText("Name"), { target: { value: "inbox" } });
  await fireEvent.input(screen.getByLabelText("Source"), { target: { value: "/imports" } });
  const input = screen.getByRole("combobox", { name: "Add tag" });
  await fireEvent.input(input, { target: { value: "Review" } });
  await fireEvent.keyDown(input, { key: "Enter" });
  const saveButton = screen.getByRole("button", { name: "Save" });
  expect(saveButton).toHaveProperty("disabled", true);
  expect(screen.getByText("Adding tag…").getAttribute("role")).toBe("status");
  await fireEvent.submit(saveButton.closest("form")!);
  expect(save).not.toHaveBeenCalled();
  finishTag(Response.json({ id: "tag-review", name: "Review", revision: 1, assignment_count: 0 }));
  await waitFor(() => expect(saveButton).toHaveProperty("disabled", false));
  expect(screen.queryByText("Adding tag…")).toBeNull();
  await fireEvent.click(saveButton);
  await waitFor(() => expect(save).toHaveBeenCalledOnce());
  expect(save.mock.calls[0]?.[0]).toMatchObject({ tags: ["Review"] });
});

it("keeps exclusions that hold line breaks when the folder changes", async () => {
  const folder = {
    name: "inbox",
    source: "/imports",
    destination: "/Inbox",
    tags: [],
    exclude: ["private\nnotes", "cache", "Icon\r"],
    exclude_patterns: ["draft\n*", "*.tmp"],
    default_excludes: true,
  };
  const save = vi.fn((body: Record<string, unknown>) =>
    Response.json({ items: [body], revision: "new", restart_required: true }),
  );
  serve({
    "GET /api/v1/settings/watches": () =>
      Response.json({ items: [folder], revision: "old", restart_required: false }),
    "PUT /api/v1/settings/watches": save,
  });
  open("watched-folders");
  await fireEvent.click(await screen.findByRole("button", { name: "Edit" }));
  await fireEvent.input(screen.getByLabelText("Destination"), { target: { value: "/Changed" } });
  const lines = screen.getByLabelText("Literal exclusions");
  expect(lines).toHaveProperty("value", "cache");
  await fireEvent.click(screen.getByRole("button", { name: "Save" }));
  await waitFor(() => expect(save).toHaveBeenCalledOnce());
  expect(save.mock.calls[0]?.[0]).toMatchObject({
    destination: "/Changed",
    exclude: folder.exclude,
    exclude_patterns: folder.exclude_patterns,
  });
  await fireEvent.click(await screen.findByRole("button", { name: "Edit" }));
  await fireEvent.input(screen.getByLabelText("Literal exclusions"), {
    target: { value: "cache\nadded" },
  });
  await fireEvent.click(screen.getByRole("button", { name: "Save" }));
  await waitFor(() => expect(save).toHaveBeenCalledTimes(2));
  expect(save.mock.calls[1]?.[0]).toMatchObject({
    destination: "/Changed",
    exclude: ["cache", "added", "private\nnotes", "Icon\r"],
    exclude_patterns: ["draft\n*", "*.tmp"],
  });
});

it.each([
  [
    "Inbox",
    'validating settings: [[watch]] "inbox" destination "Inbox" must be an absolute virtual path',
    "Destination must start with /",
  ],
  [
    "/Inbox/..",
    'watched destination "/Inbox/..": invalid name: ".."',
    "Destination has an invalid folder name",
  ],
])("shows the error for destination %s beside its field", async (destination, detail, message) => {
  serve({
    "GET /api/v1/settings/watches": () =>
      Response.json({ items: [], revision: "empty", restart_required: false }),
    "POST /api/v1/settings/watches": () => Response.json({ detail }, { status: 422 }),
  });
  open("watched-folders");
  await fireEvent.click(await screen.findByRole("button", { name: "Add folder" }));
  await fireEvent.input(screen.getByLabelText("Name"), { target: { value: "inbox" } });
  await fireEvent.input(screen.getByLabelText("Source"), { target: { value: "/imports" } });
  const field = screen.getByLabelText("Destination");
  await fireEvent.input(field, { target: { value: destination } });
  await fireEvent.click(screen.getByRole("button", { name: "Save" }));
  const alert = await screen.findByRole("alert");
  expect(alert.textContent).toBe(message);
  expect(field.closest(".field")?.contains(alert)).toBe(true);
  expect(field.getAttribute("aria-invalid")).toBe("true");
});

it.each(["watched-folders", "photos"])("handles restart not required in %s", async (section) => {
  let pending = true;
  serve({
    "GET /api/v1/settings/watches": () =>
      Response.json({ items: [], revision: "empty", restart_required: pending }),
    "GET /api/v1/settings": () =>
      Response.json(windowSettings({ map_provider: "usgs", map_restart_required: pending })),
    "GET /api/v1/photos/settings": () => Response.json({ burst_gap_seconds: 3, revision: 1 }),
    "POST /api/v1/settings/restart": () => {
      pending = false;
      return Response.json(
        { code: "restart_not_required", detail: "No restart is required." },
        { status: 409 },
      );
    },
  });
  open(section);
  await fireEvent.click(await screen.findByRole("button", { name: "Restart Docbank" }));
  await waitFor(() => expect(screen.queryByRole("button", { name: "Restart Docbank" })).toBeNull());
  if (section === "photos") {
    expect(await screen.findByRole("combobox", { name: "Maps: USGS (US only)" })).toBeTruthy();
  }
});

const inbox = {
  name: "inbox",
  source: "/imports",
  destination: "/Inbox",
  tags: ["Receipts"],
  exclude: [],
  exclude_patterns: [],
  default_excludes: true,
};

it.each([
  ["first page", { items: [], listed: 0, total: 0 }],
  [
    "later page",
    {
      items: [{ id: "tag-one", name: "One", revision: 1, assignment_count: 0 }],
      listed: 1,
      total: 2,
    },
  ],
])("keeps saved watched folders removable when the %s of tags fails", async (_page, tagPage) => {
  const remove = vi.fn((_body: Record<string, unknown>, _init?: RequestInit) =>
    Response.json({ items: [], revision: "empty", restart_required: true }),
  );
  serve({
    "GET /api/v1/settings/watches": () =>
      Response.json({ items: [inbox], revision: "one", restart_required: false }),
    "DELETE /api/v1/settings/watches": remove,
  });
  const { tags } = open("watched-folders", {}, { error: "tags failed", ...tagPage });
  expect(await screen.findByText("/imports")).toBeTruthy();
  await fireEvent.click(screen.getByRole("button", { name: "Edit" }));
  expect(screen.getByText("Couldn't load tags")).toBeTruthy();
  expect(screen.getByRole("combobox", { name: "Add tag" })).toHaveProperty(
    "disabled",
    tagPage.total === 0,
  );
  expect(screen.getByRole("button", { name: "Remove Receipts" })).toBeTruthy();
  expect(tags.onloadmore).not.toHaveBeenCalled();
  if (tagPage.total === 0) {
    await fireEvent.click(screen.getByRole("button", { name: "Try again" }));
    expect(tags.onload).toHaveBeenCalledOnce();
  }
  await fireEvent.click(screen.getByRole("button", { name: "Remove folder" }));
  expect(await screen.findByText("No watched folders")).toBeTruthy();
  expect(new Headers(remove.mock.calls[0]?.[1]?.headers).get("If-Match")).toBe('"one"');
});

it("shows saved watch tags as tags beside one Edit action", async () => {
  serve({
    "GET /api/v1/settings/watches": () =>
      Response.json({ items: [inbox], revision: "one", restart_required: false }),
  });
  open("watched-folders");
  expect(await screen.findByText("/imports")).toBeTruthy();
  expect(screen.getAllByText("Receipts").length).toBeGreaterThan(0);
  expect(screen.getAllByRole("button", { name: "Edit" })).toHaveLength(1);
  await fireEvent.click(await screen.findByRole("button", { name: "Edit" }));
  const remove = screen.getByRole("button", { name: "Remove Receipts" });
  await fireEvent.click(remove);
  expect(screen.queryByRole("button", { name: "Remove Receipts" })).toBeNull();
});

it("shows each watched folder's state and error", async () => {
  const job = (name: string, fields: object) => ({
    name: `watch:${name}`,
    status: "running",
    busy: false,
    ...fields,
  });
  serve({
    "GET /api/v1/settings/watches": () =>
      Response.json({
        items: [inbox, { ...inbox, name: "scans" }],
        revision: "one",
        restart_required: false,
      }),
    "GET /api/v1/jobs": () =>
      Response.json({
        items: [
          job("inbox", {}),
          job("scans", { status: "failed", error: "Source folder not found." }),
        ],
        lanes: [],
      }),
  });
  open("watched-folders");
  const state = async (name: string) =>
    (await screen.findByText(name)).closest(".watch")?.textContent;
  expect(await state("inbox")).toContain("Idle");
  expect(await state("scans")).toContain("Failed");
  expect(await state("scans")).toContain("Source folder not found.");
});

it("reloads watched folders changed in another window", async () => {
  let current = { items: [inbox], revision: "one", restart_required: false };
  serve({
    "GET /api/v1/settings/watches": () => Response.json(current),
    "PUT /api/v1/settings/watches": (_body, init) => {
      expect(new Headers(init?.headers).get("If-Match")).toBe('"one"');
      current = { ...current, items: [{ ...inbox, source: "/moved" }], revision: "two" };
      return Response.json({ code: "stale_revision", detail: "stale" }, { status: 412 });
    },
  });
  open("watched-folders");
  await fireEvent.click(await screen.findByRole("button", { name: "Edit" }));
  await fireEvent.click(screen.getByRole("button", { name: "Save" }));
  expect(await screen.findByText("Changed in another window.")).toBeTruthy();
  expect(screen.getByText("/moved")).toBeTruthy();
});

it.each(["save", "remove"])("keeps the form open during a pending %s", async (action) => {
  const folder = {
    name: "inbox",
    source: "/imports",
    destination: "/Inbox",
    tags: [],
    exclude: [],
    exclude_patterns: [],
    default_excludes: true,
  };
  let finish!: (response: Response) => void;
  const pending = new Promise<Response>((resolve) => (finish = resolve));
  serve({
    "GET /api/v1/settings/watches": () =>
      Response.json({ items: [folder], revision: "one", restart_required: false }),
    "PUT /api/v1/settings/watches": () => pending,
    "DELETE /api/v1/settings/watches": () => pending,
  });
  open("watched-folders");
  await fireEvent.click(await screen.findByRole("button", { name: "Edit" }));
  await fireEvent.click(
    screen.getByRole("button", { name: action === "save" ? "Save" : "Remove folder" }),
  );
  expect(screen.getByRole("button", { name: "Cancel" })).toHaveProperty("disabled", true);
  for (const label of ["Source", "Destination", "Literal exclusions", "Glob exclusions"])
    expect(screen.getByLabelText(label), label).toHaveProperty("disabled", true);
  finish(
    Response.json({
      items: action === "save" ? [folder] : [],
      revision: "two",
      restart_required: true,
    }),
  );
  expect(await screen.findByText("Restart required")).toBeTruthy();
});

it("explains the name's effect on identity beside Source when editing", async () => {
  serve({
    "GET /api/v1/settings/watches": () =>
      Response.json({ items: [inbox], revision: "one", restart_required: false }),
  });
  open("watched-folders");
  await fireEvent.click(await screen.findByRole("button", { name: "Edit" }));
  expect(
    screen.getByText(
      "Keeping the name preserves document identity when you move the same folder. Add an unrelated folder under a new name.",
    ),
  ).toBeTruthy();
});

const nameHint =
  "Example: my-documents. Use lowercase letters, numbers, hyphens, underscores, or periods. Reusing a name can update documents with matching paths. Use a new name for an unrelated folder.";
const nameRule =
  "Use only lowercase letters, numbers, hyphens (-), underscores (_), or periods (.)";
const nameDetail = (name: string) =>
  `validating settings: [[watch]] name ${JSON.stringify(name)} contains unsupported characters`;
const lengthDetail = "validating settings: [[watch]] name must contain 1-64 characters";
const sourceDetail = (name: string, source: string) =>
  `loading /srv/docbank/config.toml: [[watch]] ${JSON.stringify(name)} source ${JSON.stringify(source)} must be absolute or start with ~/`;
const noWatches = () => Response.json({ items: [], revision: "empty", restart_required: false });

async function addWatch(name: string, source = "/imports", destination = "/Inbox") {
  await fireEvent.click(await screen.findByRole("button", { name: "Add folder" }));
  await fireEvent.input(screen.getByLabelText("Name"), { target: { value: name } });
  await fireEvent.input(screen.getByLabelText("Source"), { target: { value: source } });
  await fireEvent.input(screen.getByLabelText("Destination"), { target: { value: destination } });
}

it("explains watched-folder names when adding", async () => {
  serve({ "GET /api/v1/settings/watches": noWatches });
  open("watched-folders");
  await fireEvent.click(await screen.findByRole("button", { name: "Add folder" }));
  const hint = screen.getByText(nameHint);
  expect(hint.id).toBe("watch-name-hint");
  expect(screen.getByLabelText("Name").getAttribute("aria-describedby")).toBe(
    "watch-name-hint watch-name-error",
  );
});

it.each([
  ["a".repeat(65), "/Inbox", "Use 1 to 64 characters", lengthDetail],
  ["My Documents", "Inbox", nameRule, nameDetail("My Documents")],
])(
  "shows the rule under Name for name %s with destination %s",
  async (name, destination, message, detail) => {
    serve({
      "GET /api/v1/settings/watches": noWatches,
      "POST /api/v1/settings/watches": () => Response.json({ detail }, { status: 422 }),
    });
    open("watched-folders");
    await addWatch(name, undefined, destination);
    await fireEvent.click(screen.getByRole("button", { name: "Save" }));
    const alert = await screen.findByRole("alert");
    expect(alert.textContent).toBe(message);
    expect(alert.id).toBe("watch-name-error");
    const field = screen.getByLabelText("Name");
    expect(field.closest(".field")?.contains(alert)).toBe(true);
    expect(field.getAttribute("aria-invalid")).toBe("true");
    expect(screen.queryByText(/\[\[watch\]\]|validating settings/)).toBeNull();
    expect(screen.getByLabelText("Source")).toHaveProperty("value", "/imports");
    expect(screen.getByLabelText("Destination")).toHaveProperty("value", destination);
    expect(screen.getByLabelText("Destination").getAttribute("aria-invalid")).not.toBe("true");

    await fireEvent.input(field, { target: { value: "my-documents" } });
    expect(screen.queryByRole("alert")).toBeNull();
    expect(field.getAttribute("aria-invalid")).not.toBe("true");
  },
);

it.each([
  ["inbox", nameDetail("Old Name")],
  ["My Documents", sourceDetail("archive", "relative")],
])("shows the server's own error, off Name, when saving name %s", async (name, detail) => {
  let finish!: (response: Response) => void;
  serve({
    "GET /api/v1/settings/watches": noWatches,
    "POST /api/v1/settings/watches": () => new Promise<Response>((resolve) => (finish = resolve)),
  });
  open("watched-folders");
  await addWatch(name);
  await fireEvent.click(screen.getByRole("button", { name: "Save" }));
  const field = screen.getByLabelText("Name");
  finish(Response.json({ detail }, { status: 422 }));
  const alert = await screen.findByRole("alert");
  expect(alert.textContent).toBe(detail);
  expect(field.closest(".field")?.contains(alert)).toBe(false);
  expect(field.getAttribute("aria-invalid")).not.toBe("true");
});

it("lists Photo descriptions after Search by meaning and opens it from the hash", async () => {
  serve({
    "POST /api/v1/processing/image-reader/plans": () =>
      Response.json({
        manager: "Example",
        provider: "Provider",
        model: "synthetic-model",
      }),
  });
  open("photo-descriptions");
  expect(await screen.findByText("Set in Example · Provider · synthetic-model")).toBeTruthy();
  const nav = screen.getByRole("navigation", { name: "Settings" });
  const labels = within(nav)
    .getAllByRole("button")
    .map((button) => button.textContent?.trim());
  expect(labels.indexOf("Photo descriptions")).toBe(labels.indexOf("Search by meaning") + 1);
});

it("keeps typed folder settings after Cancel, and drops them on Discard", async () => {
  let current = { items: [inbox], revision: "one", restart_required: false };
  serve({ "GET /api/v1/settings/watches": () => Response.json(current) });
  const source = () => screen.getByLabelText<HTMLInputElement>("Source");
  const edit = async () => fireEvent.click(await screen.findByRole("button", { name: "Edit" }));
  open("watched-folders");
  await edit();
  expect(screen.queryByRole("button", { name: "Discard" })).toBeNull();
  await fireEvent.input(source(), { target: { value: "/harbor/scans" } });
  await fireEvent.input(screen.getByLabelText("Glob exclusions"), { target: { value: "*.bak" } });
  await fireEvent.click(screen.getByRole("button", { name: "Cancel" }));
  await edit();
  expect(source().value).toBe("/harbor/scans");
  expect(screen.getByLabelText("Glob exclusions")).toHaveProperty("value", "*.bak");
  expect(screen.queryByText("Newer version saved")).toBeNull();

  // Another window saves the same folder before this edit returns.
  cleanup();
  current = { ...current, items: [{ ...inbox, destination: "/Moved" }], revision: "two" };
  open("watched-folders");
  await edit();
  expect(source().value).toBe("/harbor/scans");
  expect(screen.getByText("Newer version saved")).toBeTruthy();

  await fireEvent.click(screen.getByRole("button", { name: "Discard" }));
  await edit();
  expect(source().value).toBe("/imports");
  expect(screen.queryByText("Newer version saved")).toBeNull();
});

it.each([false, true])(
  "clears a saved folder's draft but keeps newer edits (reopened: %s)",
  async (reopened) => {
    let finish!: (response: Response) => void;
    const saved = { items: [{ ...inbox, source: "/first" }], revision: "two" };
    let current = { items: [inbox], revision: "one" };
    serve({
      "GET /api/v1/settings/watches": () => Response.json({ ...current, restart_required: false }),
      "PUT /api/v1/settings/watches": () => new Promise<Response>((resolve) => (finish = resolve)),
    });
    const source = () => screen.getByLabelText<HTMLInputElement>("Source");
    const edit = async () => fireEvent.click(await screen.findByRole("button", { name: "Edit" }));
    open("watched-folders");
    await edit();
    await fireEvent.input(source(), { target: { value: "/first" } });
    await fireEvent.click(screen.getByRole("button", { name: "Save" }));
    if (reopened) {
      cleanup();
      open("watched-folders");
      await edit();
      await fireEvent.input(source(), { target: { value: "/second" } });
      await fireEvent.click(screen.getByRole("button", { name: "Cancel" }));
    }
    current = saved;
    finish(Response.json({ ...saved, restart_required: true }));
    if (!reopened) await screen.findByRole("button", { name: "Edit" });
    await tick();
    cleanup();
    // A draft left behind by the save would come back over this newer folder.
    if (!reopened) current = { items: [{ ...inbox, source: "/moved" }], revision: "three" };
    open("watched-folders");
    await edit();
    expect(source().value).toBe(reopened ? "/second" : "/moved");
    expect(screen.queryByRole("button", { name: "Discard" }) !== null).toBe(reopened);
  },
);

it("keeps folder edits another window stored before this one saves", async () => {
  const saved = { items: [{ ...inbox, source: "/first" }], revision: "two" };
  let current = { items: [inbox], revision: "one" };
  serve({
    "GET /api/v1/settings/watches": () => Response.json({ ...current, restart_required: false }),
    "PUT /api/v1/settings/watches": () => {
      current = saved;
      return Response.json({ ...saved, restart_required: true });
    },
  });
  const source = () => screen.getByLabelText<HTMLInputElement>("Source");
  open("watched-folders");
  await fireEvent.click(await screen.findByRole("button", { name: "Edit" }));
  await fireEvent.input(source(), { target: { value: "/first" } });
  const key = Object.keys(localStorage).find((name) => name.includes("docbank-watched-folder"))!;
  localStorage.setItem(key, localStorage.getItem(key)!.replace("/first", "/second"));
  await fireEvent.click(screen.getByRole("button", { name: "Save" }));
  await fireEvent.click(await screen.findByRole("button", { name: "Edit" }));
  expect(source().value).toBe("/second");
});

it("keeps another window's folder edits when this form returns to the saved text", async () => {
  serve({
    "GET /api/v1/settings/watches": () =>
      Response.json({ items: [inbox], revision: "one", restart_required: false }),
  });
  const source = () => screen.getByLabelText<HTMLInputElement>("Source");
  open("watched-folders");
  await fireEvent.click(await screen.findByRole("button", { name: "Edit" }));
  await fireEvent.input(source(), { target: { value: "/first" } });
  const key = Object.keys(localStorage).find((name) => name.includes("docbank-watched-folder"))!;
  localStorage.setItem(key, localStorage.getItem(key)!.replace("/first", "/second"));
  await fireEvent.input(source(), { target: { value: "/imports" } });
  cleanup();
  open("watched-folders");
  await fireEvent.click(await screen.findByRole("button", { name: "Edit" }));
  expect(source().value).toBe("/second");
});
