import { afterEach, beforeEach, expect, it, vi } from "vite-plus/test";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/svelte";
import PeopleView from "./People.svelte";
import { People } from "./peopleState.svelte.js";
import { HiddenAccess } from "./hiddenAccess.svelte.js";
import { PhotoPreviewCache } from "./photoPreviewCache.js";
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
  grace,
  personMergeReceipt,
  personResponse,
} from "./people-test-fixtures.js";

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});
// Cards load face suggestions too; most cases have none.
beforeEach(() => {
  vi.spyOn(api, "listFaceCandidates").mockResolvedValue({ items: [], total: 0 });
  vi.spyOn(api, "planFaces").mockResolvedValue({
    enabled: true,
    download_bytes: 0,
  } as api.LocalTextPlan);
});
it("reviews the scope and download before turning on face suggestions", async () => {
  vi.spyOn(api, "listPeople").mockResolvedValue({ items: [ada] });
  const plan = {
    fingerprint: "a".repeat(64),
    scope: "Faces in Hidden photos are included.",
    enabled: false,
    download_bytes: 90000000,
  } as api.LocalTextPlan;
  vi.mocked(api.planFaces)
    .mockResolvedValueOnce(plan)
    .mockResolvedValue({ ...plan, enabled: true });
  const apply = vi.spyOn(api, "applyFaces").mockResolvedValue(plan);
  const people = new People("session", vi.fn());
  const cache = new PhotoPreviewCache("session", vi.fn());
  render(PeopleView, { people, cache, onperson: vi.fn() });
  await act(() => people.load());
  await screen.findByText(plan.scope);
  expect(screen.getByText(/Downloads .* once/)).toBeTruthy();
  expect(screen.getByRole("button", { name: "Ada 3 Library photos" })).toBeTruthy();
  expect(apply).not.toHaveBeenCalled();
  await fireEvent.click(screen.getByRole("button", { name: "Turn on" }));
  await screen.findByText(/Face suggestions are on/);
  expect(apply.mock.calls[0]![0]).toEqual({
    plan_fingerprint: plan.fingerprint,
    consent: true,
    download_bytes: 90000000,
  });
  expect(api.listFaceCandidates).toHaveBeenCalledTimes(2);
  people.dispose();
  await cache.dispose();
});

it("retries the consent read when setup succeeds but refresh fails", async () => {
  vi.spyOn(api, "listPeople").mockResolvedValue({ items: [] });
  const plan = { fingerprint: "a".repeat(64), scope: "Reviewed scope" } as api.LocalTextPlan;
  vi.mocked(api.planFaces)
    .mockResolvedValueOnce(plan)
    .mockRejectedValueOnce(new Error("Read failed"))
    .mockResolvedValue({ ...plan, enabled: true });
  vi.spyOn(api, "applyFaces").mockResolvedValue(plan);
  const people = new People("session", vi.fn());
  const cache = new PhotoPreviewCache("session", vi.fn());
  render(PeopleView, { people, cache, onperson: vi.fn() });
  await act(() => people.load());
  await fireEvent.click(await screen.findByRole("button", { name: "Turn on" }));
  await screen.findByText(/Read failed/);
  expect(screen.queryByRole("button", { name: "Turn on" })).toBeNull();
  await fireEvent.click(screen.getByRole("button", { name: "Retry" }));
  await screen.findByText(/Face suggestions are on/);
  people.dispose();
  await cache.dispose();
});

it("requires another click after the reviewed face plan changes", async () => {
  vi.spyOn(api, "listPeople").mockResolvedValue({ items: [] });
  const first = { fingerprint: "a".repeat(64), scope: "First scope" } as api.LocalTextPlan;
  const next = { fingerprint: "b".repeat(64), scope: "Updated scope" } as api.LocalTextPlan;
  vi.mocked(api.planFaces)
    .mockResolvedValueOnce(first)
    .mockResolvedValueOnce(next)
    .mockResolvedValue({ ...next, enabled: true });
  const apply = vi
    .spyOn(api, "applyFaces")
    .mockRejectedValueOnce(new APIError("Plan changed", 409, "processing_plan_changed"))
    .mockResolvedValueOnce(next);
  const people = new People("session", vi.fn());
  const cache = new PhotoPreviewCache("session", vi.fn());
  render(PeopleView, { people, cache, onperson: vi.fn() });
  await act(() => people.load());
  await screen.findByText("First scope");
  expect(screen.getByText("The model is already on this computer.")).toBeTruthy();
  await fireEvent.click(screen.getByRole("button", { name: "Turn on" }));
  await screen.findByText("Updated scope");
  expect((await screen.findByRole("alert")).textContent).toContain("Plan changed");
  expect(apply).toHaveBeenCalledTimes(1);
  await fireEvent.click(await screen.findByRole("button", { name: "Turn on" }));
  await screen.findByText(/Face suggestions are on/);
  expect(apply.mock.calls[1]![0].plan_fingerprint).toBe(next.fingerprint);
  people.dispose();
  await cache.dispose();
});

it("retries when a changed plan cannot be refreshed", async () => {
  vi.spyOn(api, "listPeople").mockResolvedValue({ items: [] });
  const plan = { fingerprint: "a".repeat(64), scope: "Reviewed scope" } as api.LocalTextPlan;
  vi.mocked(api.planFaces)
    .mockResolvedValueOnce(plan)
    .mockRejectedValueOnce(new Error("Read failed"))
    .mockResolvedValue(plan);
  vi.spyOn(api, "applyFaces").mockRejectedValueOnce(
    new APIError("Plan changed", 409, "processing_plan_changed"),
  );
  const people = new People("session", vi.fn());
  const cache = new PhotoPreviewCache("session", vi.fn());
  render(PeopleView, { people, cache, onperson: vi.fn() });
  await act(() => people.load());
  await fireEvent.click(await screen.findByRole("button", { name: "Turn on" }));
  await screen.findByText(/Read failed/);
  expect(screen.queryByRole("button", { name: "Turn on" })).toBeNull();
  await fireEvent.click(screen.getByRole("button", { name: "Retry" }));
  await screen.findByText("Reviewed scope");
  people.dispose();
  await cache.dispose();
});

it("refreshes face consent after leaving People", async () => {
  vi.spyOn(api, "listPeople").mockResolvedValue({ items: [] });
  const plan = { fingerprint: "a".repeat(64), scope: "Reviewed scope" } as api.LocalTextPlan;
  vi.mocked(api.planFaces)
    .mockResolvedValueOnce(plan)
    .mockResolvedValueOnce({ ...plan, enabled: true })
    .mockResolvedValue(plan);
  vi.spyOn(api, "applyFaces").mockResolvedValue(plan);
  const people = new People("session", vi.fn());
  const cache = new PhotoPreviewCache("session", vi.fn());
  render(PeopleView, { people, cache, onperson: vi.fn() });
  await act(() => people.load());
  await fireEvent.click(await screen.findByRole("button", { name: "Turn on" }));
  await screen.findByText(/Face suggestions are on/);
  await act(() => people.conceal());
  expect(screen.queryByText(/Face suggestions are on/)).toBeNull();
  await act(() => people.load());
  expect(await screen.findByText("Reviewed scope")).toBeTruthy();
  expect(screen.getByRole("button", { name: "Turn on" })).toBeTruthy();
  people.dispose();
  await cache.dispose();
});

it("does not restore a success message after leaving during setup", async () => {
  vi.spyOn(api, "listPeople").mockResolvedValue({ items: [] });
  const plan = { fingerprint: "a".repeat(64), scope: "Reviewed scope" } as api.LocalTextPlan;
  vi.mocked(api.planFaces).mockResolvedValue(plan);
  let finish!: (plan: api.LocalTextPlan) => void;
  vi.spyOn(api, "applyFaces").mockReturnValue(new Promise((resolve) => (finish = resolve)));
  const people = new People("session", vi.fn());
  const cache = new PhotoPreviewCache("session", vi.fn());
  render(PeopleView, { people, cache, onperson: vi.fn() });
  await act(() => people.load());
  await fireEvent.click(await screen.findByRole("button", { name: "Turn on" }));
  await act(() => people.conceal());
  await act(() => finish(plan));
  expect(screen.queryByText(/Face suggestions are on/)).toBeNull();
  people.dispose();
  await cache.dispose();
});

it.each(["success", "failure"])(
  "updates People when setup finishes after return: %s",
  async (outcome) => {
    vi.spyOn(api, "listPeople").mockResolvedValue({ items: [ada, grace] });
    const plan = { fingerprint: "a".repeat(64), scope: "Reviewed scope" } as api.LocalTextPlan;
    vi.mocked(api.planFaces).mockResolvedValue(plan);
    let finish!: (plan: api.LocalTextPlan) => void;
    let fail!: (cause: Error) => void;
    vi.spyOn(api, "applyFaces").mockReturnValue(
      new Promise((resolve, reject) => {
        finish = resolve;
        fail = reject;
      }),
    );
    const people = new People("session", vi.fn());
    const cache = new PhotoPreviewCache("session", vi.fn());
    render(PeopleView, { people, cache, onperson: vi.fn() });
    await act(() => people.load());
    await fireEvent.click(await screen.findByRole("button", { name: "Turn on" }));
    await act(() => people.conceal());
    await act(() => people.load());
    await screen.findByText("Reviewed scope");
    if (outcome === "success") {
      vi.mocked(api.planFaces).mockResolvedValue({ ...plan, enabled: true });
      await act(() => finish(plan));
      await screen.findByText(/Face suggestions are on/);
    } else {
      await act(() => fail(new Error("Download failed")));
      expect((await screen.findByRole("alert")).textContent).toContain("Download failed");
      expect(screen.getByRole("button", { name: "Turn on" })).toBeTruthy();
    }
    people.dispose();
    await cache.dispose();
  },
);

it("shows how to resume when the shared face server needs restarting", async () => {
  vi.spyOn(api, "listPeople").mockResolvedValue({ items: [] });
  const plan = {
    fingerprint: "a".repeat(64),
    scope: "Reviewed scope",
    restart_available: true,
  } as api.LocalTextPlan;
  vi.mocked(api.planFaces).mockResolvedValue(plan);
  const apply = vi
    .spyOn(api, "applyFaces")
    .mockRejectedValueOnce(
      new APIError(
        "An older embeddings helper must be restarted.",
        409,
        "embedding_restart_required",
      ),
    );
  const people = new People("session", vi.fn());
  const cache = new PhotoPreviewCache("session", vi.fn());
  render(PeopleView, { people, cache, onperson: vi.fn() });
  await act(() => people.load());
  await fireEvent.click(await screen.findByRole("button", { name: "Turn on" }));
  expect((await screen.findByRole("alert")).textContent).toContain(
    "An older embeddings helper must be restarted.",
  );
  expect(screen.getByRole("button", { name: "Turn on" })).toBeTruthy();
  apply.mockResolvedValue(plan);
  vi.mocked(api.planFaces).mockResolvedValue({ ...plan, enabled: true });
  await fireEvent.click(screen.getByRole("button", { name: "Restart and turn on" }));
  await screen.findByText(/Face suggestions are on/);
  expect(apply.mock.calls[1]![0].restart_server).toBe(true);
  people.dispose();
  await cache.dispose();
});

it("directs remote users to the computer running Docbank when restart is needed", async () => {
  vi.spyOn(api, "listPeople").mockResolvedValue({ items: [] });
  const plan = {
    fingerprint: "a".repeat(64),
    scope: "Reviewed scope",
    restart_available: false,
  } as api.LocalTextPlan;
  vi.mocked(api.planFaces).mockResolvedValue(plan);
  vi.spyOn(api, "applyFaces").mockRejectedValue(
    new APIError("Restart required", 409, "embedding_restart_required"),
  );
  const people = new People("session", vi.fn());
  const cache = new PhotoPreviewCache("session", vi.fn());
  render(PeopleView, { people, cache, onperson: vi.fn() });
  await act(() => people.load());
  await fireEvent.click(await screen.findByRole("button", { name: "Turn on" }));
  const alert = await screen.findByRole("alert");
  expect(alert.textContent).toContain(
    "An older embeddings helper is running. Open Docbank on the computer running it",
  );
  expect(screen.getAllByRole("alert")).toHaveLength(1);
  expect(screen.queryByRole("button", { name: "Restart and turn on" })).toBeNull();
  expect(screen.queryByRole("button", { name: "Turn on" })).toBeNull();
  people.dispose();
  await cache.dispose();
});

it("retries a failed face plan read", async () => {
  vi.spyOn(api, "listPeople").mockResolvedValue({ items: [] });
  const plan = { fingerprint: "a".repeat(64), scope: "Reviewed scope" } as api.LocalTextPlan;
  vi.mocked(api.planFaces)
    .mockRejectedValueOnce(new Error("Try again"))
    .mockResolvedValueOnce(plan);
  const people = new People("session", vi.fn());
  const cache = new PhotoPreviewCache("session", vi.fn());
  render(PeopleView, { people, cache, onperson: vi.fn() });
  await act(() => people.load());
  await screen.findByText(/Try again/);
  expect(screen.queryByRole("button", { name: "Turn on" })).toBeNull();
  await fireEvent.click(screen.getByRole("button", { name: "Retry" }));
  await screen.findByText("Reviewed scope");
  people.dispose();
  await cache.dispose();
});

const unlockedAccess = () => {
  const access = new HiddenAccess("session", vi.fn());
  access.acceptState({ configured: true, expires_in: 60, expires_at: "later" }, Date.now());
  return access;
};
it("keeps the search text with the applied query when the view returns", async () => {
  const read = vi.spyOn(api, "listPeople").mockResolvedValue({ items: [ada] });
  const people = new People("session", vi.fn());
  const cache = new PhotoPreviewCache("session", vi.fn());
  let view = render(PeopleView, { people, cache, onperson: vi.fn() });
  await fireEvent.input(screen.getByRole("textbox", { name: "Find people" }), {
    target: { value: "Ad" },
  });
  await fireEvent.click(screen.getByRole("button", { name: "Search" }));
  await screen.findByRole("button", { name: "Ada 3 Library photos" });
  view.unmount();
  people.conceal();
  view = render(PeopleView, { people, cache, onperson: vi.fn() });
  await people.load();
  expect(read.mock.calls.at(-1)![0]).toMatchObject({ query: "Ad" });
  expect((screen.getByRole("textbox", { name: "Find people" }) as HTMLInputElement).value).toBe(
    "Ad",
  );
  view.unmount();
  people.dispose();
  await cache.dispose();
});
it.each([false, true])("submits the dialog's rename revision after refresh=%s", async (refresh) => {
  const current = { ...grace, display_name: "Grace Murray", revision: 5 };
  vi.spyOn(api, "listPeople").mockResolvedValue({
    items: [refresh ? current : { ...grace, display_name: "Grace Hopper", revision: 5 }],
  });
  const access = new HiddenAccess("session", vi.fn());
  const people = new People("session", vi.fn(), access);
  people.items = [grace];
  const rename = vi
    .spyOn(api, "renamePerson")
    .mockImplementation(async (_id, _request, headers) => {
      if (refresh && headers?.["If-Match"] !== '"5"')
        throw new APIError("Person changed; review the current name", 412, "stale_revision");
      return personResponse(grace, { display_name: "Grace Hopper", revision: 5 });
    });
  const cache = new PhotoPreviewCache("session", vi.fn());
  const view = render(PeopleView, { people, cache, onperson: vi.fn() });
  await fireEvent.click(screen.getByRole("button", { name: "Rename" }));
  const dialog = screen.getByRole("dialog", { name: "Rename Grace" });
  if (refresh) await act(() => people.refresh());
  await fireEvent.input(within(dialog).getByRole("textbox", { name: "Person name" }), {
    target: { value: "Grace Hopper" },
  });
  await fireEvent.click(within(dialog).getByRole("button", { name: "Rename" }));
  await waitFor(() => expect(rename).toHaveBeenCalledOnce());
  if (refresh) {
    expect((await within(dialog).findByRole("alert")).textContent).toBe(
      "Person changed; review the current name",
    );
    expect(
      await screen.findByRole("button", { name: "Grace Murray 2 Library photos" }),
    ).toBeTruthy();
  } else {
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    expect(screen.getByRole("button", { name: "Grace Hopper 2 Library photos" })).toBeTruthy();
  }
  expect(rename).toHaveBeenCalledOnce();
  expect(rename.mock.calls[0]!.slice(0, 3)).toEqual([
    grace.person_id,
    { display_name: "Grace Hopper" },
    { "If-Match": `"${grace.revision}"` },
  ]);
  view.unmount();
  people.dispose();
  access.dispose();
  await cache.dispose();
});
it.each([false, true])("submits selected cards and reports a locked merge=%s", async (locked) => {
  const people = new People("session", vi.fn());
  people.items = [ada, grace];
  vi.spyOn(api, "listPeople").mockResolvedValue({ items: [grace] });
  const merge = vi
    .spyOn(api, "mergePerson")
    .mockImplementation(async (personID, request, _headers) => {
      if (locked) throw new APIError("unlock Hidden and retry the merge", 403, "hidden_locked");
      const source = [ada, grace].find(
        (person) => person.person_id === request.absorbed_person_id,
      )!;
      const survivor = [ada, grace].find((person) => person.person_id === personID)!;
      return personMergeReceipt(source, survivor, request.operation_id);
    });
  const cache = new PhotoPreviewCache("session", vi.fn());
  const view = render(PeopleView, { people, cache, onperson: vi.fn() });
  await fireEvent.click(
    screen.getByRole("checkbox", {
      name: `Select Ada · ${new Date(ada.created_at).toLocaleDateString()}`,
    }),
  );
  expect(screen.getByRole("button", { name: "Merge" }).hasAttribute("disabled")).toBe(true);
  await fireEvent.click(
    screen.getByRole("checkbox", {
      name: `Select Grace · ${new Date(grace.created_at).toLocaleDateString()}`,
    }),
  );
  await fireEvent.click(screen.getByRole("button", { name: "Merge" }));
  const dialog = screen.getByRole("dialog", { name: "Merge people" });
  // Both cards show their Library evidence side by side.
  expect(within(dialog).getByText("3 Library photos")).toBeTruthy();
  expect(within(dialog).getByText("2 Library photos")).toBeTruthy();
  expect(within(dialog).queryByRole("checkbox", { name: "Confirm merge" })).toBeNull();
  const detail = new Date(grace.created_at).toLocaleDateString();
  await fireEvent.click(within(dialog).getByRole("radio", { name: `Keep Grace · ${detail}` }));
  const confirm = within(dialog).getByRole("button", { name: "Merge" });
  expect(confirm.hasAttribute("disabled")).toBe(true);
  await fireEvent.click(within(dialog).getByRole("checkbox", { name: "Confirm merge" }));
  await fireEvent.click(confirm);
  await waitFor(() => expect(merge).toHaveBeenCalledOnce());
  expect(merge.mock.calls[0]![0]).toBe(grace.person_id);
  expect(merge.mock.calls[0]![1].absorbed_person_id).toBe(ada.person_id);
  if (locked) expect(await screen.findByText("unlock Hidden and retry the merge")).toBeTruthy();
  else await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
  view.unmount();
  people.dispose();
  await cache.dispose();
});
it("keeps portraits through in-place updates and releases them when cards clear", async () => {
  vi.stubGlobal(
    "Image",
    class {
      src = "";
      naturalWidth = 1000;
      naturalHeight = 800;
      decode() {
        return Promise.resolve();
      }
    },
  );
  let nextURL = 0;
  const revokeObjectURL = vi.fn();
  vi.stubGlobal(
    "URL",
    class extends URL {
      static createObjectURL = vi.fn(() => `blob:person-${++nextURL}`);
      static revokeObjectURL = revokeObjectURL;
    },
  );
  const people = new People("session", vi.fn());
  people.items = [
    {
      ...ada,
      photo_summary: {
        library_count: 1,
        face: {
          asset_id: "asset",
          content_version_id: "version",
          generation_id: "",
          rotation: 0,
          box: { x: 0.1, y: 0.1, width: 0.2, height: 0.2 },
        },
      },
    },
  ];
  vi.spyOn(api, "preparePhotoPreview").mockResolvedValue({
    state: "ready",
    generation_id: "ready",
  });
  const cache = new PhotoPreviewCache("session", vi.fn());
  const get = vi.spyOn(cache, "get").mockResolvedValue(new Blob(["synthetic"]));
  const view = render(PeopleView, { people, cache, onperson: vi.fn() });
  await waitFor(() => expect(screen.getByRole("img", { name: "Face of Ada" })).toBeTruthy());
  expect(get.mock.calls[0]![4]).toEqual({ person_id: ada.person_id });
  // An in-place card update with the same face keeps its portrait.
  await act(() => (people.items = [{ ...people.items[0]!, display_name: "Ada L", revision: 3 }]));
  expect(screen.getByRole("img", { name: "Face of Ada L" })).toBeTruthy();
  expect(get).toHaveBeenCalledOnce();
  await act(() => people.toggle(people.items[0]!));
  const current = people.items[0]!;
  vi.spyOn(api, "listPeople").mockResolvedValue({
    items: [
      {
        ...current,
        photo_summary: {
          ...current.photo_summary!,
          face: { ...current.photo_summary!.face!, generation_id: "ready" },
        },
      },
    ],
  });
  await act(() => people.load("Ada"));
  await waitFor(() => expect(screen.getByRole("img", { name: "Face of Ada L" })).toBeTruthy());
  await waitFor(() => expect(get).toHaveBeenCalledTimes(2));
  const portraitURL = screen.getByRole("img", { name: "Face of Ada L" }).getAttribute("src");
  revokeObjectURL.mockClear();
  await act(() => people.conceal());
  expect(revokeObjectURL).toHaveBeenCalledWith(portraitURL);
  view.unmount();
  people.dispose();
  await cache.dispose();
});
it("labels namesakes by detail, and by ID only when the details match", async () => {
  const alex1 = "00000000-0000-4000-8000-000000000011";
  const alex2 = "00000000-0000-4000-8000-000000000012";
  const alex3 = "00000000-0000-4000-8000-000000000013";
  const same = { ...grace, display_name: "Alex", display_name_folded: "alex" };
  const people = new People("session", vi.fn());
  people.items = [
    { ...same, person_id: alex1 },
    { ...same, person_id: alex2 },
    { ...same, person_id: alex3, identity_label: "alex@example.org" },
  ];
  const cache = new PhotoPreviewCache("session", vi.fn());
  const view = render(PeopleView, { people, cache, onperson: vi.fn() });
  const detail = new Date(same.created_at).toLocaleDateString();
  const checkboxes = [
    screen.getByRole("checkbox", { name: `Select Alex · ${detail} · ${alex1}` }),
    screen.getByRole("checkbox", { name: `Select Alex · ${detail} · ${alex2}` }),
    screen.getByRole("checkbox", { name: "Select Alex · alex@example.org" }),
  ];
  await fireEvent.click(checkboxes[0]!);
  await fireEvent.click(checkboxes[1]!);
  expect(
    within(screen.getByRole("region", { name: "Selected people" })).getByText(
      `Alex · ${detail} · ${alex1} and Alex · ${detail} · ${alex2} selected`,
    ),
  ).toBeTruthy();
  await fireEvent.click(screen.getByRole("button", { name: "Merge" }));
  let dialog = screen.getByRole("dialog", { name: "Merge people" });
  await fireEvent.click(
    within(dialog).getByRole("radio", { name: `Keep Alex · ${detail} · ${alex2}` }),
  );
  expect(
    within(dialog).getByText(
      `Keep Alex · ${detail} · ${alex2}. Move Alex · ${detail} · ${alex1}'s records into this person.`,
    ),
  ).toBeTruthy();
  await fireEvent.click(within(dialog).getByRole("button", { name: "Cancel" }));
  await fireEvent.click(checkboxes[1]!);
  await fireEvent.click(checkboxes[2]!);
  await fireEvent.click(screen.getByRole("button", { name: "Merge" }));
  dialog = screen.getByRole("dialog", { name: "Merge people" });
  expect(within(dialog).getByRole("radio", { name: `Keep Alex · ${detail}` })).toBeTruthy();
  expect(within(dialog).getByRole("radio", { name: "Keep Alex · alex@example.org" })).toBeTruthy();
  await fireEvent.click(within(dialog).getByRole("button", { name: "Cancel" }));
  await act(
    () => (people.items = [{ ...same, person_id: alex3, identity_label: "alex@example.org" }]),
  );
  expect(screen.getByRole("button", { name: "Alex 2 Library photos" })).toBeTruthy();
  view.unmount();
  people.dispose();
  await cache.dispose();
});

it("opens unlocked Hidden counts in Hidden and conceals them on lock", async () => {
  const access = unlockedAccess();
  const people = new People("session", vi.fn(), access);
  people.items = [
    { ...ada, photo_summary: { library_count: 3, hidden_count: 2 } },
    { ...grace, photo_summary: { library_count: 0, hidden_count: 1 } },
    {
      ...grace,
      person_id: "00000000-0000-4000-8000-000000000003",
      display_name: "Lin",
      photo_summary: { library_count: 1, hidden_count: 0 },
    },
  ];
  const cache = new PhotoPreviewCache("session", vi.fn());
  const open = vi.fn();
  const view = render(PeopleView, { people, cache, onperson: open });
  expect(screen.queryByRole("button", { name: "0 Hidden photos" })).toBeNull();
  await fireEvent.click(screen.getByRole("button", { name: "2 Hidden photos" }));
  expect(open).toHaveBeenLastCalledWith(ada.person_id, "Ada", true);
  await fireEvent.click(screen.getByRole("button", { name: "1 Hidden photo" }));
  expect(open).toHaveBeenLastCalledWith(grace.person_id, "Grace", true);
  await fireEvent.click(screen.getByRole("button", { name: "Grace 0 Library photos" }));
  expect(open).toHaveBeenLastCalledWith(grace.person_id, "Grace", true);
  // An access-scope change closes the merge dialog.
  await fireEvent.click(
    screen.getByRole("checkbox", {
      name: `Select Ada · ${new Date(ada.created_at).toLocaleDateString()}`,
    }),
  );
  await fireEvent.click(
    screen.getByRole("checkbox", {
      name: `Select Grace · ${new Date(grace.created_at).toLocaleDateString()}`,
    }),
  );
  await fireEvent.click(screen.getByRole("button", { name: "Merge" }));
  const dialog = screen.getByRole("dialog", { name: "Merge people" });
  expect(within(dialog).getByText("3 Library photos")).toBeTruthy();
  await act(() => access.acceptState({ configured: true }, Date.now() + 1));
  expect(screen.queryByRole("dialog")).toBeNull();
  // App conceals the old cards before loading the locked projection.
  await act(() => people.conceal());
  expect(screen.queryByRole("button", { name: "1 Hidden photo" })).toBeNull();
  expect(screen.queryByRole("button", { name: "2 Hidden photos" })).toBeNull();
  view.unmount();
  people.dispose();
  access.dispose();
  await cache.dispose();
});

const stubImages = () => {
  vi.stubGlobal(
    "ResizeObserver",
    class {
      observe() {}
      unobserve() {}
      disconnect() {}
    },
  );
  vi.stubGlobal(
    "Image",
    class {
      src = "";
      naturalWidth = 1000;
      naturalHeight = 800;
      decode() {
        return Promise.resolve();
      }
    },
  );
  let next = 0;
  vi.stubGlobal(
    "URL",
    class extends URL {
      static createObjectURL = vi.fn(() => `blob:face-${++next}`);
      static revokeObjectURL = vi.fn();
    },
  );
};
async function renderSuggestions(rows: ReturnType<typeof candidate>[], access?: HiddenAccess) {
  stubImages();
  vi.spyOn(api, "listPeople").mockResolvedValue({ items: [ada] });
  const list = vi
    .spyOn(api, "listFaceCandidates")
    .mockResolvedValue({ items: rows, total: rows.length });
  const people = new People("session", vi.fn(), access);
  const cache = new PhotoPreviewCache("session", vi.fn());
  const get = vi.spyOn(cache, "get").mockResolvedValue(new Blob(["synthetic"]));
  const view = render(PeopleView, { people, cache, onperson: vi.fn() });
  await act(() => people.load());
  const region = await screen.findByRole("region", { name: /Suggestions/ });
  const done = async () => {
    view.unmount();
    people.dispose();
    await cache.dispose();
  };
  return { people, list, get, region, done };
}

it("shows suggestion cards with unnamed crops and no row when there are none", async () => {
  const { region, get, list, people, done } = await renderSuggestions([
    isAda,
    { ...unnamed, faces: [candidateFace("face-4"), candidateFace("face-5")] },
  ]);
  const cards = within(region).getAllByRole("button");
  expect(cards).toHaveLength(2);
  // Each card requests one crop.
  await waitFor(() => expect(within(region).getAllByRole("img")).toHaveLength(2));
  expect(get).toHaveBeenCalledTimes(2);
  list.mockResolvedValue({ items: [], total: 0 });
  await act(() => people.suggestions.load());
  expect(screen.queryByRole("region", { name: /Suggestions/ })).toBeNull();
  await done();
});

it("renders retry and show-more controls for suggestions", async () => {
  stubImages();
  vi.spyOn(api, "listPeople").mockResolvedValue({ items: [ada] });
  const people = new People("session", vi.fn());
  people.suggestions.items = [isAda];
  people.suggestions.total = 2;
  people.suggestions.error = "Suggestions unavailable";
  const load = vi.spyOn(people.suggestions, "load").mockResolvedValue(undefined);
  const cache = new PhotoPreviewCache("session", vi.fn());
  vi.spyOn(cache, "get").mockResolvedValue(new Blob(["synthetic"]));
  const view = render(PeopleView, { people, cache, onperson: vi.fn() });
  await act(() => people.load());
  const region = await screen.findByRole("region", { name: /Suggestions/ });
  expect((await within(region).findByRole("alert")).textContent).toContain(
    "Suggestions unavailable",
  );
  load.mockClear();
  await fireEvent.click(within(region).getByRole("button", { name: "Retry" }));
  expect(load).toHaveBeenCalledExactlyOnceWith();
  await act(() => {
    people.suggestions.error = "";
  });
  load.mockClear();
  await fireEvent.click(within(region).getByRole("button", { name: "Show more" }));
  expect(load).toHaveBeenCalledExactlyOnceWith(true);
  view.unmount();
  people.dispose();
  await cache.dispose();
});

it.each([
  { label: "Is this Ada?", candidate: isAda, button: "Not Ada: face 2", face: f2 },
  { label: "Who is this?", candidate: unnamed, button: "Skip face 1", face: f1 },
])("removes a face from a $label group", async ({ label, candidate, button, face }) => {
  const { region, people, done } = await renderSuggestions([candidate]);
  const remove = vi.spyOn(people.suggestions, "removeFace").mockResolvedValue(true);
  await fireEvent.click(
    within(region).getByRole("button", { name: new RegExp(label.replace("?", "\\?")) }),
  );
  const dialog = screen.getByRole("dialog", { name: label });
  await fireEvent.click(within(dialog).getByRole("button", { name: button }));
  expect(remove).toHaveBeenCalledExactlyOnceWith(face);
  await done();
});

it("shows the write error alert for a named rejection", async () => {
  const { region, people, done } = await renderSuggestions([isAda]);
  const decide = vi.spyOn(people.suggestions, "decide").mockImplementation(async () => {
    people.suggestions.writeError = "Suggestion changed";
    return false;
  });
  await fireEvent.click(within(region).getByRole("button", { name: /Is this Ada\?/ }));
  const dialog = screen.getByRole("dialog", { name: "Is this Ada?" });
  await fireEvent.click(within(dialog).getByRole("button", { name: "Not Ada" }));
  expect(decide).toHaveBeenCalledExactlyOnceWith({ action: "reject" });
  expect((await screen.findByRole("alert")).textContent).toBe("Suggestion changed");
  await done();
});

it("shows a spinner for each review crop until it loads or fails", async () => {
  const { region, get, done } = await renderSuggestions([unnamed]);
  const loads: { resolve: (blob: Blob) => void; reject: (cause: unknown) => void }[] = [];
  get.mockImplementation(
    () => new Promise<Blob>((resolve, reject) => loads.push({ resolve, reject })),
  );
  await fireEvent.click(within(region).getByRole("button", { name: /Who is this\?/ }));
  const dialog = screen.getByRole("dialog", { name: "Who is this?" });
  await waitFor(() => expect(loads).toHaveLength(2));
  expect(within(dialog).getAllByRole("status", { name: "Loading face" })).toHaveLength(2);
  expect(dialog.querySelector(".lucide-user")).toBeNull();
  await act(() => loads[0]!.resolve(new Blob(["synthetic"])));
  await waitFor(() => expect(within(dialog).getAllByRole("img")).toHaveLength(1));
  expect(within(dialog).getAllByRole("status", { name: "Loading face" })).toHaveLength(1);
  await act(() => loads[1]!.reject(new Error("Preview unavailable")));
  await waitFor(() =>
    expect(within(dialog).queryByRole("status", { name: "Loading face" })).toBeNull(),
  );
  expect(dialog.querySelectorAll(".lucide-user")).toHaveLength(1);
  await done();
});

it.each(["existing", "new", "dismiss", "namesake"])(
  "names or dismisses a Who is this? group: %s",
  async (choice) => {
    const { region, people, done } = await renderSuggestions([unnamed]);
    const decide = vi.spyOn(people.suggestions, "decide").mockResolvedValue(true);
    const alex = ["11", "12"].map((id) => ({
      ...grace,
      person_id: `00000000-0000-4000-8000-0000000000${id}`,
      display_name: "Alex",
      display_name_folded: "alex",
    }));
    await fireEvent.click(within(region).getByRole("button", { name: /Who is this\?/ }));
    const dialog = screen.getByRole("dialog", { name: "Who is this?" });
    let confirm = within(dialog).getByRole("button", { name: "Confirm" });
    expect(confirm.hasAttribute("disabled")).toBe(true);
    if (choice === "dismiss") {
      await fireEvent.click(within(dialog).getByRole("button", { name: "Dismiss" }));
    } else {
      if (choice === "new") vi.mocked(api.listPeople).mockResolvedValue({ items: [] });
      if (choice === "namesake")
        vi.mocked(api.listPeople).mockResolvedValue({ items: [ada, ...alex] });
      await fireEvent.click(within(dialog).getByRole("button", { name: "Name this person" }));
      await fireEvent.input(screen.getByRole("combobox"), {
        target: { value: choice === "new" ? "Ana" : choice === "namesake" ? "A" : "Ad" },
      });
      await fireEvent.mouseDown(
        await screen.findByRole("option", {
          name:
            choice === "new"
              ? 'New person "Ana"'
              : choice === "namesake"
                ? "Alex · 2 people"
                : "Ada",
        }),
      );
      if (choice === "namesake") {
        const chooser = within(await screen.findByRole("dialog", { name: "Choose Alex" }));
        await fireEvent.click(chooser.getByRole("radio", { name: new RegExp(alex[1]!.person_id) }));
        await fireEvent.click(chooser.getByRole("button", { name: "Choose" }));
        confirm = within(await screen.findByRole("dialog", { name: "Who is this?" })).getByRole(
          "button",
          { name: "Confirm" },
        );
      }
      await waitFor(() => expect(confirm.hasAttribute("disabled")).toBe(false));
      await fireEvent.click(confirm);
    }
    expect(decide).toHaveBeenCalledExactlyOnceWith(
      choice === "dismiss"
        ? { action: "reject" }
        : choice === "new"
          ? { action: "new_person", display_name: "Ana" }
          : {
              action: "link",
              person_id: choice === "namesake" ? alex[1]!.person_id : ada.person_id,
            },
    );
    await done();
  },
);

it("closes the review sheet when the Hidden scope changes", async () => {
  const access = unlockedAccess();
  const { region, done } = await renderSuggestions([isAda], access);
  await fireEvent.click(within(region).getByRole("button", { name: /Is this Ada\?/ }));
  expect(screen.getByRole("dialog", { name: "Is this Ada?" })).toBeTruthy();
  await act(() => access.scope++);
  expect(screen.queryByRole("dialog")).toBeNull();
  await done();
  access.dispose();
});
