import { fakeDelay } from "./test-settle.js";
import { afterEach, beforeEach, expect, it, vi } from "vite-plus/test";
import { HiddenAccess } from "./hiddenAccess.svelte.js";
import {
  People,
  peoplePageSize,
  reviewFaces,
  suggestionCounts,
  suggestionTitle,
} from "./peopleState.svelte.js";
import * as api from "./generated/docbank.js";
import { APIError } from "./api-transport.js";
import {
  ada,
  candidate,
  candidateFace,
  f1,
  f2,
  isAda,
  unnamed,
  decided,
  grace,
  person,
  personMergeReceipt,
  personResponse,
} from "./people-test-fixtures.js";

afterEach(() => vi.restoreAllMocks());
// Cards load face suggestions too; most cases have none.
beforeEach(() => {
  vi.spyOn(api, "listFaceCandidates").mockResolvedValue({ items: [], total: 0 });
});
const merging = (people: People) => {
  people.toggle(ada);
  people.toggle(grace);
  people.startMerge();
  people.keep(grace.person_id);
  people.confirmMerge(true);
};

const facePlan: api.LocalTextPlan = {
  fingerprint: "a".repeat(64),
  vault_uid: "vault",
  profile: "local-faces",
  profile_fingerprint: "c".repeat(64),
  server: "local",
  models: ["auraface-v1"],
  vector_effect: "Adds local face suggestions",
  managed: true,
  flow: [],
  retained_classes: [],
  scope: "Reviewed scope",
  enabled: false,
  download_bytes: 0,
};

it("asks again when the installer finds a larger download", async () => {
  vi.spyOn(api, "planFaces").mockResolvedValue(facePlan);
  const apply = vi
    .spyOn(api, "applyFaces")
    .mockRejectedValueOnce(
      new APIError(
        "Download changed",
        409,
        "face_download_changed",
        undefined,
        [],
        undefined,
        1234,
      ),
    )
    .mockResolvedValueOnce(facePlan);
  const people = new People("session", vi.fn());
  await people.faceSetup.load();
  await people.faceSetup.turnOn();
  expect(people.faceSetup.plan?.download_bytes).toBe(1234);
  expect(apply).toHaveBeenCalledTimes(1);
  await people.faceSetup.turnOn();
  expect(apply.mock.calls[1]![0].download_bytes).toBe(1234);
  people.dispose();
});

it("refreshes a changed face plan and clears stale restart details", async () => {
  const plan = facePlan;
  const reread = { ...plan, fingerprint: "d".repeat(64) };
  const next = { ...plan, fingerprint: "b".repeat(64), download_bytes: 100 };
  vi.spyOn(api, "planFaces")
    .mockResolvedValueOnce(plan)
    .mockResolvedValueOnce(reread)
    .mockResolvedValue(next);
  const apply = vi
    .spyOn(api, "applyFaces")
    .mockRejectedValueOnce(new APIError("restart PID 123", 409, "embedding_restart_required"))
    .mockRejectedValueOnce(new APIError("open locally", 403, "loopback_only"))
    .mockRejectedValueOnce(new APIError("changed", 409, "processing_plan_changed"));
  const people = new People("session", vi.fn());
  await people.faceSetup.load();
  await people.faceSetup.turnOn();
  expect(apply.mock.calls[0]![0]).toEqual({
    plan_fingerprint: plan.fingerprint,
    consent: true,
    download_bytes: plan.download_bytes,
  });
  expect(people.faceSetup.restartNeeded).toBe(true);
  await people.faceSetup.turnOn(true);
  expect(apply.mock.calls[1]![0]).toEqual({
    plan_fingerprint: plan.fingerprint,
    consent: true,
    download_bytes: plan.download_bytes,
    restart_server: true,
  });
  expect(people.faceSetup.restartHint).toBeTruthy();
  await people.faceSetup.load();
  expect(people.faceSetup.restartHint).toBe("");
  expect(people.faceSetup.restartNeeded).toBe(false);
  expect(people.faceSetup.plan).toEqual(reread);
  await people.faceSetup.turnOn();
  expect(people.faceSetup.plan).toEqual(next);
  people.dispose();
});

it.each(["visible", "away", "returned", "returned with failure"])(
  "updates face setup when applying finishes: %s",
  async (when) => {
    vi.spyOn(api, "planFaces").mockResolvedValue(facePlan);
    let finish!: (plan: api.LocalTextPlan) => void;
    let fail!: (cause: Error) => void;
    vi.spyOn(api, "applyFaces").mockReturnValue(
      new Promise((resolve, reject) => {
        finish = resolve;
        fail = reject;
      }),
    );
    const people = new People("session", vi.fn());
    await people.faceSetup.load();
    const pending = people.faceSetup.turnOn();
    if (when !== "visible") people.faceSetup.conceal();
    if (when.startsWith("returned")) await people.faceSetup.load();
    if (when === "returned with failure") {
      fail(new Error("Download failed"));
    } else {
      finish(facePlan);
    }
    await pending;
    if (when === "away") expect(people.faceSetup.plan).toBeUndefined();
    else if (when === "returned with failure") {
      expect(people.faceSetup.error).toContain("Download failed");
      expect(people.faceSetup.plan).toEqual(facePlan);
    } else expect(people.faceSetup.plan).toEqual({ ...facePlan, enabled: true });
    people.dispose();
  },
);

it("keeps face setup hidden when a read started after returning resolves after setup succeeds", async () => {
  let reread!: (plan: api.LocalTextPlan) => void;
  vi.spyOn(api, "planFaces")
    .mockResolvedValueOnce(facePlan)
    .mockReturnValueOnce(new Promise((resolve) => (reread = resolve)));
  let finish!: (plan: api.LocalTextPlan) => void;
  vi.spyOn(api, "applyFaces").mockReturnValue(new Promise((resolve) => (finish = resolve)));
  const people = new People("session", vi.fn());
  await people.faceSetup.load();
  const pending = people.faceSetup.turnOn();
  people.faceSetup.conceal();
  const returned = people.faceSetup.load();
  finish(facePlan);
  await pending;
  reread(facePlan);
  await returned;
  expect(people.faceSetup.plan).toBeUndefined();
  people.dispose();
});

it("retries a failed face plan read", async () => {
  vi.spyOn(api, "planFaces")
    .mockRejectedValueOnce(new Error("Try again"))
    .mockResolvedValueOnce(facePlan);
  const people = new People("session", vi.fn());
  await people.faceSetup.load();
  expect(people.faceSetup.error).toContain("Try again");
  expect(people.faceSetup.plan).toBeUndefined();
  await people.faceSetup.load();
  expect(people.faceSetup.plan).toEqual(facePlan);
  people.dispose();
});

it("clears cards without loading while a failed Hidden lock is unresolved", async () => {
  const access = new HiddenAccess("session", vi.fn());
  access.lockError = "Lock failed";
  const read = vi.spyOn(api, "listPeople").mockResolvedValue({ items: [grace] });
  const people = new People("session", vi.fn(), access);
  people.items = [grace];
  await people.load();
  expect(people.items).toEqual([]);
  expect(read).not.toHaveBeenCalled();
  people.dispose();
  access.dispose();
});

it("pages the projection", async () => {
  const read = vi
    .spyOn(api, "listPeople")
    .mockResolvedValueOnce({ items: [ada], next_cursor: "next" })
    .mockResolvedValueOnce({ items: [grace] });
  const people = new People("session", vi.fn());
  await people.load();
  await people.load("", true);
  expect(people.items.map((row) => row.person_id)).toEqual([ada.person_id, grace.person_id]);
  expect(read.mock.calls[1]![0]).toEqual({
    query: "",
    limit: peoplePageSize,
    photo_summary: true,
    cursor: "next",
  });
  people.dispose();
});

it("retries from the first page when a saved People cursor expires", async () => {
  const read = vi
    .spyOn(api, "listPeople")
    .mockResolvedValueOnce({ items: [ada], next_cursor: "stale" })
    .mockRejectedValueOnce(new APIError("People scope changed", 422, "cursor_expired"))
    .mockResolvedValueOnce({ items: [grace] });
  const people = new People("session", vi.fn());
  await people.load();
  await people.load(people.query, true);
  expect(people.error).toBe("People scope changed");
  await people.retry();
  expect(people.items).toEqual([grace]);
  expect(read.mock.calls[2]![0]).not.toHaveProperty("cursor");
  people.dispose();
});

it.each(["valid", "empty", "wrong person", "invalid revision", "wrong ETag"])(
  "renames with a %s response",
  async (result) => {
    const read = vi.spyOn(api, "listPeople");
    const saved = await personResponse(ada, { display_name: "Zoe", revision: 3 }).json();
    const body =
      result === "empty"
        ? {}
        : {
            ...saved,
            ...(result === "wrong person" ? { person_id: "someone-else" } : {}),
            ...(result === "invalid revision" ? { revision: 0 } : {}),
          };
    const rename = vi.spyOn(api, "renamePerson").mockResolvedValue(
      Response.json(body, {
        headers: {
          ETag: result === "wrong ETag" ? '"4"' : result === "invalid revision" ? '"0"' : '"3"',
        },
      }),
    );
    const changed = vi.fn();
    const people = new People("session", vi.fn(), undefined, changed);
    people.items = [ada];
    people.query = "Ada";
    people.cursor = "old-page";
    people.toggle(ada);
    read.mockResolvedValue({ items: result === "valid" ? [] : [ada] });
    expect(await people.rename(ada, " Zoe ")).toBe(result === "valid");
    expect(rename.mock.calls[0]!.slice(0, 3)).toEqual([
      ada.person_id,
      { display_name: "Zoe" },
      { "If-Match": '"2"' },
    ]);
    if (result !== "valid") {
      expect(people.writeError).toBe("Invalid person response.");
      expect(changed).not.toHaveBeenCalled();
      expect(people.items).toEqual([ada]);
      expect(people.selected).toEqual([]);
      expect(read.mock.calls.map(([params]) => params?.query)).toEqual(["Ada", "Zoe"]);
      people.dispose();
      return;
    }
    expect(people.items).toEqual([]);
    expect(people.cursor).toBeUndefined();
    expect(people.selected[0]).toMatchObject({
      person_id: ada.person_id,
      display_name: "Zoe",
      revision: 3,
    });
    expect(changed).toHaveBeenCalledWith(ada.person_id, "Zoe");
    expect(read).toHaveBeenCalledOnce();
    expect(read.mock.calls[0]![0]).toMatchObject({ query: "Ada" });
    expect(read.mock.calls[0]![0]).not.toHaveProperty("cursor");
    people.dispose();
  },
);

it.each([
  "valid",
  "empty",
  "wrong survivor",
  "wrong source",
  "wrong operation",
  "missing merge ID",
  "wrong ETag",
])("reloads after merging with a %s receipt", async (result) => {
  const kept = { ...grace, revision: 5, photo_summary: { library_count: 3 } };
  const read = vi.spyOn(api, "listPeople").mockResolvedValue({ items: [kept] });
  const merge = vi.spyOn(api, "mergePerson").mockImplementation(async (_, request) => {
    const receipt = await personMergeReceipt(ada, grace, request.operation_id).json();
    const body =
      result === "empty"
        ? {}
        : {
            ...receipt,
            ...(result === "wrong survivor" ? { survivor_person_id: "someone-else" } : {}),
            ...(result === "wrong source" ? { absorbed_person_id: "someone-else" } : {}),
            ...(result === "wrong operation"
              ? { operation_id: "00000000-0000-4000-8000-000000000098" }
              : {}),
            ...(result === "missing merge ID" ? { merge_id: "" } : {}),
          };
    return Response.json(body, { headers: { ETag: result === "wrong ETag" ? '"4"' : '"5"' } });
  });
  const changed = vi.fn();
  const people = new People("session", vi.fn(), undefined, changed);
  people.items = [ada, grace];
  people.cursor = "old-page";
  merging(people);
  expect(await people.submitMerge()).toBe(result === "valid");
  expect(merge.mock.calls[0]!.slice(0, 3)).toEqual([
    grace.person_id,
    { absorbed_person_id: ada.person_id, absorbed_revision: 2, operation_id: expect.any(String) },
    { "If-Match": '"4"' },
  ]);
  expect(people.items).toEqual([kept]);
  expect(people.merge).toBeUndefined();
  expect(people.selected).toEqual([]);
  expect(read.mock.calls[0]![0]).not.toHaveProperty("cursor");
  if (result === "valid")
    expect(changed).toHaveBeenCalledExactlyOnceWith(ada.person_id, "Grace", grace.person_id);
  else {
    expect(changed).not.toHaveBeenCalled();
    expect(people.writeError).toBe("Invalid person merge response.");
  }
  people.dispose();
});

it.each([
  [409, "person_merge_conflict"],
  [409, "person_retired"],
] as const)("shows the server detail and reloads after merge HTTP %s %s", async (status, code) => {
  const detail = "Review face face-a on version version-a; more faces also conflict";
  const read = vi.spyOn(api, "listPeople").mockResolvedValue({ items: [grace] });
  vi.spyOn(api, "mergePerson").mockRejectedValue(new APIError(detail, status, code));
  const people = new People("session", vi.fn());
  people.items = [ada, grace];
  people.cursor = "old-page";
  merging(people);
  expect(await people.submitMerge()).toBe(false);
  expect(people.writeError).toBe(detail);
  expect(people.items).toEqual([grace]);
  expect(people.selected).toEqual(code === "person_retired" ? [] : [ada, grace]);
  expect(people.merge).toBeUndefined();
  expect(read.mock.calls[0]![0]).not.toHaveProperty("cursor");
  people.dispose();
});

it("recovers after rename HTTP 422", async () => {
  const read = vi.spyOn(api, "listPeople").mockResolvedValue({ items: [grace] });
  const detail = "Name is too long";
  vi.spyOn(api, "renamePerson").mockRejectedValue(new APIError(detail, 422, "validation"));
  const people = new People("session", vi.fn());
  people.items = [ada, grace];
  people.cursor = "old-page";
  people.toggle(ada);
  people.toggle(grace);
  expect(await people.rename(ada, "x".repeat(1000))).toBe(false);
  expect(people.writeError).toBe(detail);
  expect(people.selected).toEqual([ada, grace]);
  expect(people.items).toEqual([ada, grace]);
  expect(people.cursor).toBe("old-page");
  expect(read).not.toHaveBeenCalled();
  people.dispose();
});

it("keeps two selections across searches and starts a merge", async () => {
  vi.spyOn(api, "listPeople")
    .mockResolvedValueOnce({ items: [ada] })
    .mockResolvedValueOnce({
      items: [
        grace,
        person("00000000-0000-4000-8000-000000000003", {
          display_name: "Gary",
          display_name_folded: "gary",
        }),
      ],
    });
  const people = new People("session", vi.fn());
  await people.load("Ada");
  people.toggle(people.items[0]!);
  await people.load("G");
  people.toggle(people.items[0]!);
  people.toggle(people.items[1]!);
  expect(people.selected).toEqual([ada, grace]);
  people.startMerge();
  expect(people.merge?.pair).toEqual([ada, grace]);
  expect(people.merge?.keep).toBeUndefined();
  people.dispose();
});

it("reports sign-in expiry", async () => {
  vi.spyOn(api, "listPeople").mockRejectedValue(new APIError("Sign in", 401, "unauthorized"));
  const failed = vi.fn();
  const people = new People("session", failed);
  await people.load();
  expect(failed).toHaveBeenCalled();
  expect(people.error).toBe("Sign in");
  people.dispose();
});

it.each(["rename", "merge", "load"])("conceals names after a late %s response", async (action) => {
  let reject!: (cause: Error) => void;
  let finish!: (page: api.PersonPage) => void;
  const read = vi.spyOn(api, "listPeople");
  if (action === "load")
    read.mockImplementation(
      () =>
        new Promise((resolve) => {
          finish = resolve;
        }),
    );
  else if (action === "merge")
    vi.spyOn(api, "mergePerson").mockImplementation(
      () =>
        new Promise((_, fail) => {
          reject = fail;
        }),
    );
  else
    vi.spyOn(api, "renamePerson").mockImplementation(
      () =>
        new Promise((_, fail) => {
          reject = fail;
        }),
    );
  const people = new People("session", vi.fn());
  people.items = [ada, grace];
  merging(people);
  const pending =
    action === "load"
      ? people.load("Grace")
      : action === "merge"
        ? people.submitMerge()
        : people.rename(ada, "Ada L");
  people.conceal();
  if (action === "load") finish({ items: [grace] });
  else reject(new APIError("Invalid input", 422, "validation"));
  await pending;
  expect(people.items).toEqual([]);
  expect(people.selected).toEqual([]);
  expect(people.merge).toBeUndefined();
  expect(people.writeError).toBe("");
  expect(people.busy).toBe(false);
  if (action === "load") {
    expect(read).toHaveBeenCalledOnce();
    expect(read.mock.calls[0]![1]!.signal!.aborted).toBe(true);
  } else expect(read).not.toHaveBeenCalled();
  people.dispose();
});

it.each([true, false])(
  "confirms a lost rename response after leaving People, committed=%s",
  async (committed) => {
    let reject!: (cause: Error) => void;
    let rows = [ada];
    const read = vi.spyOn(api, "listPeople").mockImplementation(async () => ({ items: rows }));
    vi.spyOn(api, "renamePerson").mockImplementation(
      () =>
        new Promise((_, fail) => {
          if (committed) rows = [{ ...ada, display_name: "Zoe", revision: 3 }];
          else rows = [];
          reject = fail;
        }),
    );
    const changed = vi.fn();
    const people = new People("session", vi.fn(), undefined, changed);
    people.items = [ada, grace];
    merging(people);
    const pending = people.rename(ada, " Zoe ");
    people.conceal();
    reject(new TypeError("Response lost"));
    expect(await pending).toBe(false);
    if (committed) expect(changed).toHaveBeenCalledExactlyOnceWith(ada.person_id, "Zoe");
    else expect(changed).not.toHaveBeenCalled();
    expect(read).toHaveBeenCalledExactlyOnceWith(
      { query: "Zoe", limit: peoplePageSize, photo_summary: true },
      { session: "session", signal: expect.any(AbortSignal) },
    );
    expect(people.items).toEqual([]);
    expect(people.selected).toEqual([]);
    expect(people.merge).toBeUndefined();
    expect(people.writeError).toBe("");
    people.dispose();
  },
);

it("confirms a lost merge response after leaving People without restoring the directory", async () => {
  let reject!: (cause: Error) => void;
  let rows = [ada, grace];
  const read = vi.spyOn(api, "listPeople").mockImplementation(async () => ({ items: rows }));
  const merge = vi
    .spyOn(api, "mergePerson")
    .mockImplementationOnce(
      () =>
        new Promise((_, fail) => {
          rows = [grace];
          reject = fail;
        }),
    )
    .mockImplementation(async (_, request) => personMergeReceipt(ada, grace, request.operation_id));
  const changed = vi.fn();
  const people = new People("session", vi.fn(), undefined, changed);
  people.items = rows;
  merging(people);
  const pending = people.submitMerge();
  people.conceal();
  reject(new TypeError("Response lost"));
  expect(await pending).toBe(true);
  expect(merge).toHaveBeenCalledTimes(2);
  expect(merge.mock.calls[1]).toEqual(merge.mock.calls[0]);
  expect(changed).toHaveBeenCalledExactlyOnceWith(ada.person_id, "Grace", grace.person_id);
  expect(read).not.toHaveBeenCalled();
  expect(people.items).toEqual([]);
  expect(people.selected).toEqual([]);
  expect(people.merge).toBeUndefined();
  expect(people.writeError).toBe("");
  people.dispose();
});

it("refreshes People when a merge is confirmed after leaving and returning", async () => {
  let finish!: () => void;
  let rows = [ada, grace];
  vi.spyOn(api, "listPeople").mockImplementation(async () => ({ items: rows }));
  const merge = vi
    .spyOn(api, "mergePerson")
    .mockRejectedValueOnce(new TypeError("Response lost"))
    .mockImplementation(
      (_, request) =>
        new Promise((resolve) => {
          finish = () => {
            rows = [grace];
            resolve(personMergeReceipt(ada, grace, request.operation_id));
          };
        }),
    );
  const people = new People("session", vi.fn());
  people.items = rows;
  merging(people);
  const pending = people.submitMerge();
  await vi.waitFor(() => expect(merge).toHaveBeenCalledTimes(2));
  people.conceal();
  await people.load();
  expect(people.items).toEqual([ada, grace]);
  finish();
  expect(await pending).toBe(true);
  expect(people.items).toEqual([grace]);
  people.dispose();
});

it.each(["network failure", 503, "body fails"])(
  "replays an uncertain merge after %s once",
  async (status) => {
    vi.spyOn(api, "listPeople").mockResolvedValue({ items: [grace] });
    const merge = vi.spyOn(api, "mergePerson");
    if (status === "body fails")
      merge.mockResolvedValueOnce(
        new Response(
          new ReadableStream({
            start(controller) {
              controller.error(new TypeError("Response body lost"));
            },
          }),
          { status: 200 },
        ),
      );
    else
      merge.mockRejectedValueOnce(
        typeof status === "number"
          ? new APIError("Response lost", status, "")
          : new TypeError("Response lost"),
      );
    merge.mockImplementation(async (_, request) =>
      personMergeReceipt(ada, grace, request.operation_id),
    );
    const changed = vi.fn();
    const people = new People("session", vi.fn(), undefined, changed);
    merging(people);
    expect(await people.submitMerge()).toBe(true);
    expect(merge).toHaveBeenCalledTimes(2);
    expect(merge.mock.calls[1]).toEqual(merge.mock.calls[0]);
    expect(changed).toHaveBeenCalledExactlyOnceWith(ada.person_id, "Grace", grace.person_id);
    expect(people.merge).toBeUndefined();
    expect(people.selected).toEqual([]);
    people.dispose();
  },
);

it.each([404, 412, 503, "invalid receipt"])(
  "leaves a merge unconfirmed after replay %s",
  async (result) => {
    vi.spyOn(api, "listPeople").mockResolvedValue({ items: [ada, grace] });
    const merge = vi
      .spyOn(api, "mergePerson")
      .mockRejectedValueOnce(new TypeError("Response lost"))
      .mockImplementation(async () => {
        if (typeof result === "number") throw new APIError("Unconfirmed", result, "");
        return Response.json({});
      });
    const changed = vi.fn();
    const people = new People("session", vi.fn(), undefined, changed);
    merging(people);
    expect(await people.submitMerge()).toBe(false);
    expect(changed).not.toHaveBeenCalled();
    expect(merge).toHaveBeenCalledTimes(2);
    expect(merge.mock.calls[1]).toEqual(merge.mock.calls[0]);
    expect(people.selected).toEqual([]);
    people.dispose();
  },
);

it("refreshes the loaded cards in place after a change elsewhere", async () => {
  const rows = Array.from({ length: 60 }, (_, index) =>
    person(`00000000-0000-4000-8000-${String(index + 100).padStart(12, "0")}`, {
      display_name: `p${index}`,
      display_name_folded: `p${index}`,
    }),
  );
  let server = rows;
  const read = vi.spyOn(api, "listPeople").mockImplementation(async (params) => {
    const start = Number(params?.cursor ?? 0);
    const end = start + params!.limit!;
    return {
      items: server.slice(start, end),
      ...(end < server.length ? { next_cursor: String(end) } : {}),
    };
  });
  const people = new People("session", vi.fn());
  await people.load("p");
  await people.load("p", true);
  people.toggle(rows[0]!);
  people.toggle(rows[30]!);
  // Another tab renames p0 and merges p1 away.
  server = [
    { ...rows[0]!, display_name: "P renamed", display_name_folded: "p renamed", revision: 5 },
    ...rows.slice(2),
  ];
  read.mockClear();
  await people.refresh();
  expect(read.mock.calls.every(([params]) => params?.query === "p")).toBe(true);
  expect(people.items).toHaveLength(48);
  expect(people.items[0]).toMatchObject({
    display_name: "P renamed",
    display_name_folded: "p renamed",
    revision: 5,
  });
  expect(people.items.some((row) => row.person_id === rows[1]!.person_id)).toBe(false);
  expect(people.cursor).toBe("48");
  expect(people.selected.map((row) => [row.person_id, row.revision])).toEqual([
    [rows[0]!.person_id, 5],
    [rows[30]!.person_id, 4],
  ]);
  people.dispose();
});

it("keeps the cards and reports a failed People refresh", async () => {
  vi.spyOn(api, "listPeople")
    .mockResolvedValueOnce({ items: [ada, grace] })
    .mockRejectedValueOnce(new APIError("Unavailable", 503, "unavailable"));
  const people = new People("session", vi.fn());
  await people.load();
  await expect(people.refresh()).rejects.toThrow("Unavailable");
  expect(people.items).toEqual([ada, grace]);
  people.dispose();
});

it("recovers a stale confirmed merge after refreshing the cards", async () => {
  const renamed = { ...ada, display_name: "Ada Lovelace", revision: 3 };
  const currentGrace = { ...grace, revision: 5 };
  const read = vi.spyOn(api, "listPeople").mockResolvedValue({ items: [renamed, currentGrace] });
  const merge = vi
    .spyOn(api, "mergePerson")
    .mockRejectedValue(new APIError("People changed; select them again", 412, "stale_revision"));
  const people = new People("session", vi.fn());
  people.items = [ada, grace];
  merging(people);
  await people.refresh();
  expect(await people.submitMerge()).toBe(false);
  expect(merge.mock.calls[0]!.slice(0, 3)).toEqual([
    grace.person_id,
    { absorbed_person_id: ada.person_id, absorbed_revision: 2, operation_id: expect.any(String) },
    { "If-Match": '"4"' },
  ]);
  expect(merge).toHaveBeenCalledOnce();
  expect(read).toHaveBeenCalledTimes(2);
  expect(people.writeError).toBe("People changed; select them again");
  expect(people.merge).toBeUndefined();
  expect(people.selected).toEqual([]);
  expect(people.items).toEqual([renamed, currentGrace]);
  people.dispose();
});

it("loads suggestions once with the cards and shows more by offset", async () => {
  vi.spyOn(api, "listPeople").mockResolvedValue({ items: [ada] });
  const rows = Array.from({ length: 30 }, (_, index) =>
    candidate(`candidate-${index}`, [candidateFace(`face-${index}`)], {
      suggested_person_id: ada.person_id,
      display_name: "Ada",
    }),
  );
  const list = vi.spyOn(api, "listFaceCandidates").mockImplementation(async (params) => ({
    items: rows.slice(params!.offset!, params!.offset! + params!.limit!),
    total: rows.length,
  }));
  const people = new People("session", vi.fn());
  await people.load();
  await vi.waitFor(() => expect(people.suggestions.items).toHaveLength(24));
  // A search keeps the loaded suggestions.
  await people.load("Ad");
  expect(list).toHaveBeenCalledOnce();
  await people.suggestions.load(true);
  expect(list.mock.calls.map(([params]) => params)).toEqual([
    { limit: peoplePageSize, offset: 0 },
    { limit: peoplePageSize, offset: 24 },
  ]);
  expect(people.suggestions.items).toHaveLength(30);
  expect(people.suggestions.total).toBe(30);
  people.dispose();
});

it("counts faces and photos and titles both questions", () => {
  expect(suggestionTitle(isAda)).toBe("Is this Ada?");
  expect(suggestionTitle(unnamed)).toBe("Who is this?");
  expect(suggestionCounts(isAda.faces)).toBe("3 faces · 2 photos");
  expect(suggestionCounts([f1])).toBe("1 face · 1 photo");
  const pairedMember = candidateFace("face-raw", {
    content_version_id: "version-raw",
    preview: { ...f1.preview, content_version_id: "version-raw" },
  });
  expect(suggestionCounts([f1, pairedMember])).toBe("2 faces · 1 photo");
});

it("keeps the open review's candidate and revision during refresh", async () => {
  const list = vi.spyOn(api, "listFaceCandidates").mockResolvedValue({ items: [isAda], total: 1 });
  const decide = vi.spyOn(api, "decideFaceCandidate").mockResolvedValue(decided(isAda, "rejected"));
  const people = new People("session", vi.fn());
  await people.suggestions.load();
  people.suggestions.open(isAda);
  list.mockResolvedValue({ items: [{ ...isAda, revision: 9, faces: [f2] }], total: 1 });
  await people.suggestions.load();
  expect(people.suggestions.review?.candidate).toEqual(isAda);
  await people.suggestions.decide({ action: "reject" });
  expect(decide).toHaveBeenCalledWith(
    isAda.candidate_id,
    { action: "reject" },
    { "If-Match": `"${isAda.revision}"` },
    expect.anything(),
  );
  people.dispose();
});

it.each([
  [{ action: "link", person_id: ada.person_id }, true],
  [{ action: "reject" }, false],
] as const)("settles a group and refreshes linked people: %o", async (decision, cards) => {
  vi.spyOn(api, "listFaceCandidates")
    .mockResolvedValueOnce({ items: [isAda], total: 1 })
    .mockResolvedValue({ items: [], total: 0 });
  const decide = vi
    .spyOn(api, "decideFaceCandidate")
    .mockResolvedValue(decided(isAda, decision.action === "reject" ? "rejected" : "linked"));
  const read = vi.spyOn(api, "listPeople").mockResolvedValue({ items: [ada] });
  const people = new People("session", vi.fn());
  await people.suggestions.load();
  people.suggestions.open(isAda);
  expect(await people.suggestions.decide(decision)).toBe(true);
  expect(decide).toHaveBeenCalledExactlyOnceWith(
    "candidate-ada",
    decision.action === "reject"
      ? decision
      : { ...decision, face_ids: isAda.faces.map((face) => face.face_id) },
    expect.anything(),
    expect.objectContaining({ session: "session" }),
  );
  expect(people.suggestions.review).toBeUndefined();
  expect(people.suggestions.items).toEqual([]);
  expect(read).toHaveBeenCalledTimes(cards ? 1 : 0);
  people.dispose();
});

it.each([
  [412, "stale_revision", true],
  [409, "person_candidate_decided", true],
  [503, "unavailable", false],
] as const)("handles a %i failed suggestion decision", async (status, code, reread) => {
  const fresh = { ...isAda, revision: 5 };
  vi.spyOn(api, "listFaceCandidates")
    .mockResolvedValueOnce({ items: [isAda], total: 1 })
    .mockResolvedValue({ items: [fresh], total: 1 });
  const decide = vi
    .spyOn(api, "decideFaceCandidate")
    .mockRejectedValueOnce(new APIError("Suggestion changed", status, code))
    .mockResolvedValue(decided(fresh));
  const people = new People("session", vi.fn());
  await people.suggestions.load();
  people.suggestions.open(isAda);
  expect(await people.suggestions.decide({ action: "link", person_id: ada.person_id })).toBe(false);
  expect(people.suggestions.writeError).toBe("Suggestion changed");
  expect(people.suggestions.review?.candidate).toEqual(reread ? undefined : isAda);
  expect(people.suggestions.items).toEqual([reread ? fresh : isAda]);
  people.suggestions.open(reread ? fresh : isAda);
  expect(people.suggestions.busy).toBe(false);
  await people.suggestions.decide({ action: "link", person_id: ada.person_id });
  expect(decide.mock.calls[1]![2]).toEqual({
    "If-Match": `"${reread ? fresh.revision : isAda.revision}"`,
  });
  people.dispose();
});

it("ignores a decision that settles after the cards are concealed", async () => {
  vi.spyOn(api, "listFaceCandidates").mockResolvedValue({ items: [isAda], total: 1 });
  let settle!: (value: ReturnType<typeof decided>) => void;
  vi.spyOn(api, "decideFaceCandidate").mockImplementation(
    () => new Promise((resolve) => (settle = resolve)),
  );
  const people = new People("session", vi.fn());
  await people.suggestions.load();
  people.suggestions.open(isAda);
  const pending = people.suggestions.decide({ action: "reject" });
  people.conceal();
  settle(decided(isAda));
  expect(await pending).toBe(false);
  expect(people.suggestions.items).toEqual([]);
  expect(people.suggestions.review).toBeUndefined();
  people.dispose();
});

it("ranks a group's name search by its first face", async () => {
  const read = vi.spyOn(api, "listPeople").mockResolvedValue({ items: [ada] });
  const people = new People("session", vi.fn());
  people.suggestions.open(unnamed);
  await people.suggestions.searchNames(" Ad ");
  expect(read).toHaveBeenCalledExactlyOnceWith(
    { query: "Ad", limit: 100, recent_first: true, face_id: "face-1" },
    expect.objectContaining({ session: "session" }),
  );
  expect(people.suggestions.names).toMatchObject({ status: "ready", people: [ada] });
  people.dispose();
});

it("refreshes suggestions with the cards and reports a failure", async () => {
  vi.spyOn(api, "listPeople").mockResolvedValue({ items: [ada] });
  const initial = Array.from({ length: 48 }, (_, index) => ({
    ...isAda,
    candidate_id: `group-${index}`,
  }));
  const updated = initial.map((row) => ({ ...unnamed, candidate_id: row.candidate_id }));
  const list = vi
    .spyOn(api, "listFaceCandidates")
    .mockResolvedValueOnce({ items: initial.slice(0, 24), total: 48 })
    .mockResolvedValueOnce({ items: initial.slice(24), total: 48 })
    .mockResolvedValueOnce({ items: updated.slice(0, 24), total: 48 })
    .mockResolvedValueOnce({ items: updated.slice(24), total: 48 })
    .mockRejectedValue(new APIError("Unavailable", 503, "unavailable"));
  const people = new People("session", vi.fn());
  await people.load();
  await vi.waitFor(() => expect(people.suggestions.items).toEqual(initial.slice(0, 24)));
  await people.suggestions.load(true);
  expect(people.suggestions.items).toEqual(initial);
  await people.refresh();
  expect(people.suggestions.items).toEqual(updated);
  expect(list.mock.calls.map(([query]) => query!.offset)).toEqual([0, 24, 0, 24]);
  expect(people.suggestions.loading).toBe(false);
  await expect(people.refresh()).resolves.toBeUndefined();
  await vi.waitFor(() => expect(people.suggestions.error).toBe("Unavailable"));
  expect(people.suggestions.items).toEqual(updated);
  expect(list).toHaveBeenCalledTimes(5);
  people.dispose();
});

it("continues a split namesake group and retries the same page", async () => {
  const other = { ...ada, person_id: "other-ada" };
  const read = vi
    .spyOn(api, "listPeople")
    .mockResolvedValueOnce({ items: [ada], next_cursor: "next", same_name_continues: true })
    .mockRejectedValueOnce(new APIError("Unavailable", 503, "unavailable"))
    .mockResolvedValueOnce({ items: [ada, other] });
  const people = new People("session", vi.fn());
  people.suggestions.open(unnamed);
  await people.suggestions.searchNames("Ada");
  expect(people.suggestions.names.people).toEqual([ada]);
  expect(people.suggestions.names.incompleteName).toBe("ada");
  await people.suggestions.searchNames("Ada", true);
  expect(people.suggestions.names.people).toEqual([ada]);
  await people.suggestions.searchNames("Ada", true);
  expect(people.suggestions.names.people).toEqual([ada, other]);
  expect(people.suggestions.names.incompleteName).toBe("");
  expect(read.mock.calls.slice(1).map((call) => call[0]?.cursor)).toEqual(["next", "next"]);
  people.dispose();
});

it.each(["named", "unnamed subset", "unnamed all"])(
  "removes a face from review: %s",
  async (mode) => {
    const named = mode === "named";
    const row = named ? isAda : unnamed;
    const list = vi.spyOn(api, "listFaceCandidates").mockResolvedValue({ items: [row], total: 1 });
    vi.spyOn(api, "listPeople").mockResolvedValue({ items: [] });
    const faceDecision = vi
      .spyOn(api, "decidePhotoFace")
      .mockResolvedValue({ receipt_id: "receipt" });
    const decide = vi.spyOn(api, "decideFaceCandidate").mockResolvedValue(decided(unnamed));
    const people = new People("session", vi.fn());
    try {
      await people.suggestions.load();
      people.suggestions.open(row);
      expect(await people.suggestions.removeFace(named ? f2 : f1)).toBe(true);
      if (named) {
        expect(faceDecision.mock.calls[0]![1]).toMatchObject({
          action: "reject",
          face_id: f2.face_id,
          person_id: ada.person_id,
        });
        expect(people.suggestions.review).toBeUndefined();
        expect(list).toHaveBeenCalledTimes(2);
        return;
      }
      await people.suggestions.load();
      expect(reviewFaces(people.suggestions.review!).map((face) => face.face_id)).toEqual([
        f2.face_id,
      ]);
      if (mode === "unnamed all") {
        await people.suggestions.removeFace(f2);
        expect(people.suggestions.review?.candidate).toBeUndefined();
        expect(reviewFaces(people.suggestions.review!)).toEqual([]);
        expect(faceDecision).not.toHaveBeenCalled();
        return;
      }
      expect(faceDecision).not.toHaveBeenCalled();
      await people.suggestions.decide({ action: "new_person", display_name: "Morgan" });
      expect(decide).toHaveBeenCalledWith(
        unnamed.candidate_id,
        { action: "new_person", display_name: "Morgan", face_ids: [f2.face_id] },
        expect.anything(),
        expect.anything(),
      );
    } finally {
      people.dispose();
    }
  },
);

it.each(["conceal", "dispose"] as const)(
  "keeps overlapping suggestion responses hidden after %s",
  async (action) => {
    const list = vi
      .spyOn(api, "listFaceCandidates")
      .mockResolvedValueOnce({ items: [isAda], total: 1 });
    const people = new People("session", vi.fn());
    await people.suggestions.load();
    const pending: {
      resolve: (value: { items: api.FaceCandidate[]; total: number }) => void;
      reject: (cause: unknown) => void;
    }[] = [];
    list.mockImplementation(
      () => new Promise((resolve, reject) => pending.push({ resolve, reject })),
    );
    people.suggestions.open(unnamed);
    let finishNames!: (value: { items: (typeof ada)[] }) => void;
    vi.spyOn(api, "listPeople").mockImplementation(
      () =>
        new Promise((resolve) => {
          finishNames = resolve;
        }),
    );
    const names = people.suggestions.searchNames("Ada");
    const old = people.suggestions.load();
    const recent = people.suggestions.load();
    if (action === "conceal") people.conceal();
    else people.dispose();
    pending[0]!.resolve({ items: [isAda], total: 1 });
    pending[1]!.reject(new APIError("Old error", 503, "unavailable"));
    finishNames({ items: [ada] });
    await Promise.all([old, recent, names]);
    expect(people.suggestions.names.people).toEqual([]);
    expect(people.suggestions.items).toEqual([]);
    expect(people.suggestions.error).toBe("");
    expect(people.suggestions.loading).toBe(false);
    people.dispose();
  },
);

it("keeps suggestion cards unique when a reopened group shifts the next offset page", async () => {
  const first = Array.from({ length: peoplePageSize }, (_, index) => ({
    ...isAda,
    candidate_id: `candidate-${index}`,
  }));
  const following = Array.from({ length: 9 }, (_, index) => ({
    ...isAda,
    candidate_id: `later-${index}`,
  }));
  const reopened = { ...isAda, candidate_id: "reopened" };
  const refreshed = [reopened, ...first, ...following];
  const list = vi
    .spyOn(api, "listFaceCandidates")
    .mockResolvedValueOnce({ items: first, total: 34 })
    .mockResolvedValueOnce({ items: [first.at(-1)!, ...following.slice(0, 5)], total: 34 })
    .mockResolvedValueOnce({ items: following.slice(5), total: 34 })
    .mockResolvedValueOnce({ items: refreshed.slice(0, 24), total: 34 })
    .mockResolvedValueOnce({ items: refreshed.slice(24), total: 34 });
  const people = new People("session", vi.fn());
  try {
    await people.suggestions.load();
    await people.suggestions.load(true);
    expect(people.suggestions.items).toHaveLength(33);
    expect(new Set(people.suggestions.items.map((item) => item.candidate_id)).size).toBe(33);
    expect(people.suggestions.offset).toBe(people.suggestions.total);
    expect(list.mock.calls.map(([params]) => params!.offset)).toEqual([0, 24, 30]);
    await people.suggestions.load();
    expect(people.suggestions.items).toEqual(refreshed);
  } finally {
    people.dispose();
  }
});

it.each(["initial load", "refresh"])(
  "releases the Hidden lock queue after a stalled %s",
  async (entry) => {
    vi.useFakeTimers();
    vi.spyOn(AbortSignal, "timeout").mockImplementation((milliseconds) => {
      const timeout = new AbortController();
      void fakeDelay(milliseconds).then(() =>
        timeout.abort(new DOMException("Timed out", "TimeoutError")),
      );
      return timeout.signal;
    });
    vi.mocked(api.listFaceCandidates).mockRestore();
    vi.spyOn(api, "listPeople").mockResolvedValue({ items: [ada] });
    let candidateReads = 0;
    const fetcher = vi.fn((url: string, options: RequestInit) =>
      url.endsWith("/face-candidates?limit=24&offset=0")
        ? candidateReads++
          ? Promise.resolve(Response.json({ items: [unnamed], total: 1 }))
          : new Promise<Response>((_resolve, reject) => {
              options.signal!.addEventListener("abort", () => reject(options.signal!.reason), {
                once: true,
              });
            })
        : Promise.resolve(Response.json({ configured: true })),
    );
    vi.stubGlobal("fetch", fetcher);
    const access = new HiddenAccess("session", vi.fn());
    const people = new People("session", vi.fn(), access);
    people.suggestions.started = entry === "refresh";
    if (entry === "refresh") people.suggestions.items = [isAda];
    const refresh = entry === "refresh" ? people.refresh() : people.load();
    await vi.advanceTimersByTimeAsync(0);
    let locked = false;
    const lock = access.lock().then((result) => (locked = result));
    try {
      await vi.advanceTimersByTimeAsync(29_999);
      expect(locked).toBe(false);
      expect(
        fetcher.mock.calls.find(([url]) => url.includes("face-candidates"))![1].signal!.aborted,
      ).toBe(false);
      await vi.advanceTimersByTimeAsync(1);
      expect(locked).toBe(true);
      expect(
        fetcher.mock.calls.find(([url]) => url.includes("face-candidates"))![1].signal!.aborted,
      ).toBe(true);
      expect(people.items).toEqual([ada]);
      expect(people.suggestions.loading).toBe(false);
      expect(people.suggestions.error).toContain("Timed out");
      expect(people.suggestions.items).toEqual(entry === "refresh" ? [isAda] : []);
      expect(fetcher.mock.calls.map(([url]) => url.split("?")[0])).toEqual([
        ...(entry === "initial load" ? ["/api/v1/processing/faces/plans"] : []),
        "/api/v1/people/face-candidates",
        "/api/v1/photos/hidden/lock",
      ]);
      await people.suggestions.retry();
      expect(people.suggestions.items).toEqual([unnamed]);
      expect(people.suggestions.error).toBe("");
      expect(people.suggestions.loading).toBe(false);
      expect(candidateReads).toBe(2);
    } finally {
      people.dispose();
      access.dispose();
      await refresh;
      await lock;
      vi.clearAllTimers();
      vi.useRealTimers();
      vi.unstubAllGlobals();
    }
  },
);

it.each(["initial load", "refresh"])(
  "updates person cards while suggestions remain pending on %s",
  async (entry) => {
    vi.mocked(api.listFaceCandidates).mockRestore();
    const cards = vi.spyOn(api, "listPeople").mockResolvedValue({ items: [grace] });
    if (entry === "refresh") cards.mockResolvedValueOnce({ items: [ada], next_cursor: "next" });
    let finish!: (response: Response) => void;
    vi.stubGlobal(
      "fetch",
      vi.fn((url: string) => {
        expect(url).toBe("/api/v1/people/face-candidates?limit=24&offset=0");
        return new Promise<Response>((resolve) => {
          finish = resolve;
        });
      }),
    );
    const access = new HiddenAccess("session", vi.fn());
    const people = new People("session", vi.fn(), access);
    people.items = [ada];
    people.suggestions.started = entry === "refresh";
    people.suggestions.items = entry === "refresh" ? [isAda] : [];
    let refreshed = false;
    const pending = (entry === "refresh" ? people.refresh() : people.load()).then(() => {
      refreshed = true;
    });
    try {
      await vi.waitFor(() =>
        expect(people.items).toEqual(entry === "refresh" ? [ada, grace] : [grace]),
      );
      await vi.waitFor(() => expect(finish).toBeDefined());
      expect(refreshed).toBe(entry === "initial load");
      expect(people.suggestions.loading).toBe(true);
      expect(people.suggestions.items).toEqual(entry === "refresh" ? [isAda] : []);
      finish(Response.json({ items: [unnamed], total: 1 }));
      await pending;
      await access.settled();
      await vi.waitFor(() => expect(people.suggestions.loading).toBe(false));
      expect(refreshed).toBe(true);
      expect(people.suggestions.items).toEqual([unnamed]);
      expect(people.suggestions.error).toBe("");
    } finally {
      people.dispose();
      access.dispose();
      finish?.(Response.json({ items: [], total: 0 }));
      await pending;
      vi.unstubAllGlobals();
    }
  },
);
