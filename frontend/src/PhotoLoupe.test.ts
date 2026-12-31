import { afterEach, expect, it, vi } from "vite-plus/test";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/svelte";
import userEvent from "@testing-library/user-event";
import { tick } from "svelte";
import { formatDate } from "./format.js";
import { APIError } from "./api-transport.js";
import { PhotoFaces } from "./photoFaces.svelte.js";
import PhotoLoupe from "./PhotoLoupe.svelte";
import PhotoLoupeImage from "./PhotoLoupeImage.svelte";
import { Photos } from "./photos.svelte.js";
import type { PhotoPreviewCache } from "./photoPreviewCache.js";
import * as api from "./generated/docbank.js";
import { photo, mapPhoto, photoFace } from "./photo-test-fixtures.js";
import * as photoRotation from "./photoRotation.js";

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});
function setup() {
  vi.spyOn(api, "listPhotoFaces").mockResolvedValue({ faces: [], assertions: [], people: [] });
  let counter = 0;
  Object.defineProperty(URL, "createObjectURL", {
    configurable: true,
    value: vi.fn(() => `blob:synthetic-${++counter}`),
  });
  Object.defineProperty(URL, "revokeObjectURL", { configurable: true, value: vi.fn() });
  Object.defineProperty(HTMLImageElement.prototype, "decode", {
    configurable: true,
    value: vi.fn(async () => {}),
  });
  const items = Array.from({ length: 9 }, (_, index) => {
    const item = photo(index + 1);
    item.previews.grid = { state: "ready", generation_id: `grid-${index + 1}` };
    return item;
  });
  const photos = new Photos("scoped", vi.fn());
  photos.items = items;
  photos.total = 9;
  const preview = vi.spyOn(photos, "preview").mockImplementation(async (item, size) => ({
    state: "ready",
    generation_id: `${size}-${item.node_id}`,
  }));
  const get = vi.fn(async (_asset: string, _generation: string) => new Blob(["synthetic-jpeg"]));
  const faces = new PhotoFaces("scoped", vi.fn());
  faces.version = items[4]!.content_version_id;
  const props = {
    faces,
    photo: items[4]!,
    error: "",
    photos,
    cache: { get } as unknown as PhotoPreviewCache,
    items,
    canLoadMore: false,
    onmove: vi.fn(),
    onchoose: vi.fn(),
    onclose: vi.fn(),
    onretry: vi.fn(),
  };
  return { props, preview, get };
}
it.each(["Enter", "Escape"])(
  "focuses face placement and returns to Add face after %s",
  async (key) => {
    const { props } = setup();
    const user = userEvent.setup();
    vi.spyOn(HTMLElement.prototype, "clientWidth", "get").mockReturnValue(1000);
    vi.spyOn(HTMLElement.prototype, "clientHeight", "get").mockReturnValue(400);
    props.photo.rotation = 90;
    const correctedBox = { x: 0.1, y: 0.2, width: 0.3, height: 0.4 };
    const correctRotation = vi.spyOn(photoRotation, "drawnPhotoFace").mockReturnValue(correctedBox);
    const add = vi.spyOn(props.faces, "add").mockResolvedValue(true);
    const { container } = render(PhotoLoupe, props);
    await screen.findByText("Fit preview");
    const button = screen.getByRole("button", { name: "Add face" }) as HTMLButtonElement;
    expect(button.disabled).toBe(true);
    await fireEvent.click(button);
    expect(screen.queryByRole("button", { name: "Position face on Photo 5.jpg" })).toBeNull();
    const image = container.querySelector<HTMLImageElement>(".photo-viewport img")!;
    Object.defineProperty(image, "naturalWidth", { value: 1000 });
    Object.defineProperty(image, "naturalHeight", { value: 800 });
    await fireEvent.load(image);
    await waitFor(() => expect(button.disabled).toBe(false));
    button.focus();
    await user.keyboard("{Enter}");
    const placement = screen.getByRole("button", { name: "Position face on Photo 5.jpg" });
    await waitFor(() => expect(document.activeElement).toBe(placement));
    const box = container.querySelector<HTMLElement>(".keyboard-region")!;
    const left = parseFloat(box.style.left);
    await user.keyboard("{ArrowRight}");
    expect(parseFloat(box.style.left)).toBeGreaterThan(left);
    expect(props.onmove).not.toHaveBeenCalled();
    // Safari's Escape that closes an input method keeps the face placement open.
    await fireEvent.keyDown(placement.closest(".photo-loupe")!, { key: "Escape", keyCode: 229 });
    expect(screen.getByRole("button", { name: "Cancel face" })).toBe(button);
    await user.keyboard(`{${key}}`);
    await waitFor(() => expect(document.activeElement).toBe(button));
    expect(screen.getByRole("button", { name: "Add face" })).toBe(button);
    expect(screen.queryByRole("button", { name: "Position face on Photo 5.jpg" })).toBeNull();
    if (key === "Enter") {
      expect(add).toHaveBeenCalledOnce();
      expect(correctRotation).toHaveBeenCalledWith(expect.any(Object), 90);
      expect(add).toHaveBeenCalledWith(correctedBox);
    } else expect(add).not.toHaveBeenCalled();
  },
);

it("shows grid, fit and large and preserves zoom", async () => {
  const { props, preview } = setup();
  const view = render(PhotoLoupe, props);
  await screen.findByText("Grid preview");
  await screen.findByText("Fit preview");
  await view.rerender({ ...props, reloadRevision: 1 });
  await waitFor(() =>
    expect(
      preview.mock.calls.filter(([item, size]) => item.node_id === 5 && size === "fit"),
    ).toHaveLength(2),
  );
  expect(preview.mock.calls.filter(([, size]) => size === "large")).toHaveLength(0);
  const viewport = view.container.querySelector<HTMLElement>(".photo-viewport")!;
  const pan = viewport.querySelector<HTMLElement>(".pan")!;
  await fireEvent.doubleClick(viewport, { clientX: 0, clientY: 0 });
  const transform = pan.style.transform;
  await screen.findByText("Large preview");
  expect(viewport.querySelector(".pan")).toBe(pan);
  expect(pan.style.transform).toBe(transform);
  await fireEvent.doubleClick(viewport);
  await fireEvent.doubleClick(viewport);
  expect(preview.mock.calls.filter(([, size]) => size === "large")).toHaveLength(1);
  await view.rerender({ ...props, reloadRevision: 2 });
  await waitFor(() =>
    expect(preview.mock.calls.filter(([, size]) => size === "large")).toHaveLength(2),
  );
  await screen.findByText("Large preview");
  await waitFor(() =>
    expect(
      preview.mock.calls.filter(([item, size]) => item.node_id === 5 && size === "fit"),
    ).toHaveLength(3),
  );
  await tick();
  expect(screen.getByText("Large preview")).toBeTruthy();
  expect(view.container.querySelector(".photo-viewport")).toBe(viewport);
  expect(pan.style.transform).toBe(transform);
  await view.rerender({
    ...props,
    photo: { ...props.photo, content_version_id: "fresh-version" },
    reloadRevision: 2,
  });
  await screen.findByText("Fit preview");
  expect(preview.mock.calls.filter(([, size]) => size === "large")).toHaveLength(2);
  expect(view.container.querySelector(".photo-viewport")).not.toBe(viewport);
  expect(view.container.querySelector<HTMLElement>(".pan")!.style.transform).toBe(
    "translate(0px) scale(1)",
  );
  await fireEvent.keyDown(screen.getByRole("dialog"), { key: "ArrowRight" });
  expect(props.onmove).toHaveBeenCalledWith(1);
  await fireEvent.doubleClick(view.container.querySelector(".photo-viewport")!);
  await screen.findByText("Large preview");
  const largeRequests = preview.mock.calls.filter(([, size]) => size === "large").length;
  const pending = view.rerender({
    ...props,
    photo: { ...props.photo, content_version_id: "fresh-version" },
    reloadRevision: 3,
  });
  view.unmount();
  await pending;
  await tick();
  expect(preview.mock.calls.filter(([, size]) => size === "large")).toHaveLength(largeRequests);
  expect(URL.revokeObjectURL).toHaveBeenCalled();
});

it("ignores late image bytes after navigation and retains fit on a failed upgrade", async () => {
  const { props, preview, get } = setup();
  let finish!: (blob: Blob) => void;
  get.mockImplementationOnce(() => new Promise((resolve) => (finish = resolve)));
  const view = render(PhotoLoupe, { ...props, items: [] });
  await waitFor(() => expect(get).toHaveBeenCalled());
  await view.rerender({ ...props, photo: props.items[5]!, items: [] });
  finish(new Blob(["late"]));
  await screen.findByText("Fit preview");
  expect(view.container.querySelector(".photo-viewport img")?.getAttribute("alt")).toBe(
    "Photo 6.jpg",
  );
  expect(URL.createObjectURL).toHaveBeenCalledTimes(2);
  preview.mockRejectedValueOnce(new Error("Upgrade failed"));
  await fireEvent.doubleClick(view.container.querySelector(".photo-viewport")!);
  await screen.findByText("Upgrade failed");
  expect(screen.getByText("Fit preview")).toBeTruthy();
  expect(screen.queryByRole("navigation", { name: "Photos in current result" })).toBeNull();
  await fireEvent.doubleClick(view.container.querySelector(".photo-viewport")!);
  await fireEvent.doubleClick(view.container.querySelector(".photo-viewport")!);
  await screen.findByText("Large preview");
  expect(screen.queryByText("Upgrade failed")).toBeNull();
});

it("shows paging recovery and preserves fractional exposure with readable orientation", async () => {
  const { props } = setup();
  props.photos.error = "Photo continuation expired";
  props.photo.exposure_time_seconds = 0.4;
  props.photo.orientation = 6;
  props.photo.iso = 640;
  props.photo.f_number = 3.2;
  props.photo.exposure_bias_ev = -1.5;
  props.photo.focal_length_mm = 85;
  const view = render(PhotoLoupe, { ...props, metadataOpen: true });
  await screen.findByText("Photo continuation expired");
  await fireEvent.click(screen.getByRole("button", { name: "Retry navigation" }));
  expect(props.onretry).toHaveBeenCalledOnce();
  expect(screen.getByText("0.4 s")).toBeTruthy();
  expect(screen.getByText("Rotated 90° clockwise")).toBeTruthy();
  for (const value of ["640", "f/3.2", "-1.5 EV", "85 mm"])
    expect(screen.getByText(value)).toBeTruthy();
  for (const [seconds, label] of [
    [0.004, "1/250 s"],
    [0.000125, "1/8000 s"],
    [0.4, "0.4 s"],
    [0.0167, "0.0167 s"],
    [2, "2 s"],
  ] as const) {
    await view.rerender({ ...props, photo: { ...props.photo, exposure_time_seconds: seconds } });
    expect(screen.getByText(label)).toBeTruthy();
  }
});

it("keeps the displayed image when a newly published preview cannot be read", async () => {
  const { props, preview } = setup();
  const view = render(PhotoLoupe, props);
  await screen.findByText("Fit preview");
  const image = () => view.container.querySelector<HTMLImageElement>(".photo-viewport img");
  const shown = image()!.src;
  preview.mockRejectedValue(new APIError("Preview unavailable", 503, "photo_preview_unavailable"));
  const published = {
    ...props.photo,
    previews: {
      ...props.photo.previews,
      fit: { state: "ready" as const, generation_id: "fit-new" },
    },
  };
  await view.rerender({ ...props, photo: published });
  await screen.findByText("Preview unavailable");
  expect(image()?.src).toBe(shown);
  expect(URL.revokeObjectURL).not.toHaveBeenCalledWith(shown);
});

it("keeps the zoomed viewport when only the preview generation changes", async () => {
  const { props, preview } = setup();
  const view = render(PhotoLoupe, props);
  await screen.findByText("Fit preview");
  const viewport = view.container.querySelector<HTMLElement>(".photo-viewport")!;
  const pan = viewport.querySelector<HTMLElement>(".pan")!;
  await fireEvent.doubleClick(viewport, { clientX: 0, clientY: 0 });
  await screen.findByText("Large preview");
  const transform = pan.style.transform;
  const published = {
    ...props.photo,
    previews: {
      ...props.photo.previews,
      fit: { state: "ready" as const, generation_id: "fit-new" },
    },
  };
  await view.rerender({ ...props, photo: published });
  await waitFor(() =>
    expect(preview.mock.calls.some(([item]) => item.previews.fit.generation_id === "fit-new")).toBe(
      true,
    ),
  );
  expect(view.container.querySelector(".photo-viewport")).toBe(viewport);
  expect(viewport.querySelector(".pan")).toBe(pan);
  expect(pan.style.transform).toBe(transform);
});

it("keeps the reload note and reuses the large preview on zoom", async () => {
  const { props } = setup();
  const note = "This photo is no longer in the refreshed result.";
  const view = render(PhotoLoupe, { ...props, items: [], note });
  await screen.findByText("Fit preview");
  expect(screen.getByRole("alert").textContent).toContain(note);
  expect(screen.getByRole("button", { name: "Reload photo" })).toBeTruthy();
  const viewport = view.container.querySelector(".photo-viewport")!;
  await fireEvent.doubleClick(viewport);
  await screen.findByText("Large preview");
  const created = vi.mocked(URL.createObjectURL).mock.calls.length;
  await fireEvent.doubleClick(viewport);
  await fireEvent.doubleClick(viewport);
  await new Promise((resolve) => setTimeout(resolve, 0));
  await tick();
  expect(URL.createObjectURL).toHaveBeenCalledTimes(created);
});

it.each(["photo", "reload"])(
  "keeps a newer retry busy after an obsolete retry settles on %s",
  async (replacement) => {
    const { props, preview, get } = setup();
    get.mockRejectedValue(new Error("Grid failed"));
    preview.mockRejectedValue(new Error("Fit failed"));
    const view = render(PhotoLoupe, { ...props, items: [], reloading: true });
    await screen.findByText("Fit failed");
    expect(screen.getByText("No preview")).toBeTruthy();
    expect(
      (screen.getByRole("button", { name: "Retry preview" }) as HTMLButtonElement).disabled,
    ).toBe(true);
    await view.rerender({ ...props, items: [], reloading: false });
    await screen.findByText("Fit failed");
    let finishOld!: (slot: { state: "ready"; generation_id: string }) => void,
      rejectNew!: (cause: Error) => void;
    preview.mockImplementationOnce(() => new Promise((resolve) => (finishOld = resolve)));
    await fireEvent.click(screen.getByRole("button", { name: "Retry preview" }));
    expect(screen.getByText("Loading preview…")).toBeTruthy();
    const changed = {
      ...props,
      items: [],
      photo: replacement === "photo" ? props.items[5]! : props.photo,
      reloadRevision: replacement === "reload" ? 1 : 0,
    };
    await view.rerender(changed);
    await screen.findByText("Fit failed");
    preview.mockImplementationOnce(() => new Promise((_, fail) => (rejectNew = fail)));
    await fireEvent.click(screen.getByRole("button", { name: "Retry preview" }));
    finishOld({ state: "ready", generation_id: "obsolete" });
    await new Promise((resolve) => setTimeout(resolve, 0));
    await tick();
    const retry = screen.getByRole("button", { name: "Retry preview" }) as HTMLButtonElement;
    expect(retry.disabled).toBe(true);
    expect(screen.getByText("Loading preview…")).toBeTruthy();
    rejectNew(new Error("Retry failed"));
    await screen.findByText("Retry failed");
    await waitFor(() => expect(retry.disabled).toBe(false));
    expect(screen.getByText("No preview")).toBeTruthy();
    get.mockResolvedValue(new Blob(["synthetic"]));
    preview.mockResolvedValue({ state: "ready", generation_id: "recovered" });
    await fireEvent.click(screen.getByRole("button", { name: "Retry preview" }));
    await screen.findByText("Fit preview");
    expect(screen.queryByRole("alert")).toBeNull();
  },
);

it.each(["preview", "original"] as const)(
  "releases each rejected %s URL before retry or close",
  async (operation) => {
    const { props, get } = setup();
    get.mockImplementation(
      async (_asset, generation, _signal?: AbortSignal, reload = false) =>
        new Blob([generation.startsWith("fit") && !reload ? "broken" : "valid"]),
    );
    const createURL = vi.mocked(URL.createObjectURL).getMockImplementation()!,
      brokenURLs = new Set<string>();
    vi.mocked(URL.createObjectURL).mockImplementation((blob) => {
      const url = createURL(blob);
      if (blob instanceof Blob && blob.size === 6) brokenURLs.add(url);
      return url;
    });
    vi.spyOn(props.photos, "original").mockResolvedValue("blob:broken-original");
    vi.spyOn(HTMLImageElement.prototype, "decode").mockImplementation(function (
      this: HTMLImageElement,
    ) {
      return this.src === "blob:synthetic-1"
        ? Promise.resolve()
        : Promise.reject(new Error("Decode failed"));
    });
    const view = render(PhotoLoupe, { ...props, items: [] });
    await screen.findByText("Grid preview");
    await screen.findByText("Decode failed");
    for (let attempt = 0; attempt < 3; attempt++) {
      const button = await screen.findByRole("button", {
        name: operation === "preview" ? "Retry preview" : "View original",
      });
      await waitFor(() => expect((button as HTMLButtonElement).disabled).toBe(false));
      await fireEvent.click(button);
      const objectURL =
        operation === "preview" ? `blob:synthetic-${attempt + 3}` : "blob:broken-original";
      await waitFor(() =>
        expect(
          vi.mocked(URL.revokeObjectURL).mock.calls.filter(([url]) => url === objectURL),
        ).toHaveLength(operation === "preview" ? 1 : attempt + 1),
      );
    }
    if (operation === "preview") {
      vi.mocked(HTMLImageElement.prototype.decode).mockImplementation(function (
        this: HTMLImageElement,
      ) {
        return brokenURLs.has(this.src)
          ? Promise.reject(new Error("Decode failed"))
          : Promise.resolve();
      });
      const retry = screen.getByRole("button", { name: "Retry preview" }) as HTMLButtonElement;
      await waitFor(() => expect(retry.disabled).toBe(false));
      await fireEvent.click(retry);
      await screen.findByText("Fit preview");
      expect(screen.queryByText("Decode failed")).toBeNull();
    }
    const released = vi.mocked(URL.revokeObjectURL).mock.calls.length;
    view.unmount();
    expect(URL.revokeObjectURL).toHaveBeenCalledTimes(released + (operation === "preview" ? 2 : 1));
  },
);

it.each([false, true])(
  "serializes neighboring fit requests and hydrates compact neighbors, compact=%s",
  async (compact) => {
    const { props, preview } = setup();
    let release!: () => void;
    preview.mockImplementation(async (item, size) => {
      if (item.asset_id === "photo-3") await new Promise<void>((resolve) => (release = resolve));
      return { state: "ready", generation_id: `${size}-${item.node_id}` };
    });
    const lookup = vi
      .spyOn(props.photos, "lookup")
      .mockImplementation(async (id) => photo(Number(id.split("-")[1])));
    const items = compact
      ? props.items.map((item, index) => ({
          ...mapPhoto(index + 1),
          previews: { grid: item.previews.grid },
        }))
      : props.items;
    render(PhotoLoupe, { ...props, items });
    await screen.findByText("Fit preview");
    await waitFor(() => expect(release).toBeTypeOf("function"));
    expect(preview.mock.calls.map(([item]) => item.asset_id)).toEqual(["photo-5", "photo-3"]);
    release();
    await waitFor(() => expect(preview).toHaveBeenCalledTimes(5));
    expect(preview.mock.calls.map(([item, size]) => [item.asset_id, size])).toEqual(
      ["photo-5", "photo-3", "photo-4", "photo-6", "photo-7"].map((id) => [id, "fit"]),
    );
    expect(lookup.mock.calls.map(([id]) => id)).toEqual(
      compact ? ["photo-3", "photo-4", "photo-6", "photo-7"] : [],
    );
  },
);

it("requests zoom quality once per zoom gesture", async () => {
  const onzoom = vi.fn();
  const view = render(PhotoLoupeImage, {
    url: "",
    name: "Synthetic photo",
    onzoom,
    onmove: vi.fn(),
  });
  await fireEvent.doubleClick(view.container.querySelector(".photo-viewport")!);
  expect(onzoom).toHaveBeenCalledOnce();
});

it("ignores the second tap of the double tap that opened the photo", async () => {
  const onzoom = vi.fn();
  const view = render(PhotoLoupeImage, {
    url: "",
    name: "Synthetic photo",
    onzoom,
    onmove: vi.fn(),
  });
  const viewport = view.container.querySelector<HTMLElement>(".photo-viewport")!;
  await fireEvent.click(viewport, { detail: 2 });
  await fireEvent.doubleClick(viewport, { detail: 2 });
  expect(viewport.dataset.zoomed).toBeUndefined();
  expect(onzoom).not.toHaveBeenCalled();
  await fireEvent.click(viewport, { detail: 1 });
  await fireEvent.click(viewport, { detail: 2 });
  await fireEvent.doubleClick(viewport, { detail: 2 });
  expect(viewport.dataset.zoomed).toBe("true");
  expect(onzoom).toHaveBeenCalledOnce();
});

it("resets a touch swipe before requesting navigation when the current photo remains mounted", async () => {
  const onmove = vi.fn(() => expect(pan.style.transform).toBe("translate(0px) scale(1)"));
  const view = render(PhotoLoupeImage, {
    url: "",
    name: "Synthetic photo",
    onzoom: vi.fn(),
    onmove,
  });
  const viewport = view.container.querySelector<HTMLElement>(".photo-viewport")!;
  const pan = viewport.querySelector<HTMLElement>(".pan")!;
  for (const [type, x] of [
    ["pointerdown", 200],
    ["pointermove", 50],
    ["pointerup", 50],
  ] as const) {
    const event = new MouseEvent(type, { clientX: x, clientY: 100, bubbles: true, button: 0 });
    Object.defineProperties(event, { pointerType: { value: "touch" }, pointerId: { value: 1 } });
    await fireEvent(viewport, event);
  }
  expect(onmove).toHaveBeenCalledWith(1);
});

it.each(["failed", "retained"] as const)(
  "shows a terminal %s fit without Retry or an endless loading placeholder",
  async (scenario) => {
    const { props, preview } = setup();
    const state = scenario === "retained" ? "failed" : scenario;
    if (scenario !== "retained") props.photo.previews.grid = { state };
    preview.mockResolvedValue({ state });
    const view = render(PhotoLoupe, { ...props, items: [] });
    if (scenario === "retained") {
      await screen.findByText(
        "Preview unavailable for this version. Download this photo from Documents.",
      );
      expect(screen.getByText("Grid preview")).toBeTruthy();
    } else await screen.findByText("No preview");
    expect(screen.queryByText("Loading preview…")).toBeNull();
    expect(screen.queryByRole("button", { name: "Retry preview" })).toBeNull();
    await fireEvent.doubleClick(view.container.querySelector(".photo-viewport")!);
    await waitFor(() =>
      expect(preview.mock.calls.filter(([, size]) => size === "large")).toHaveLength(1),
    );
    await fireEvent.doubleClick(view.container.querySelector(".photo-viewport")!);
    await fireEvent.doubleClick(view.container.querySelector(".photo-viewport")!);
    expect(preview.mock.calls.filter(([, size]) => size === "large")).toHaveLength(1);
  },
);

it.each(["visible", "delayed"] as const)(
  "clears a grid failure when the fit preview displays after a %s grid failure",
  async (timing) => {
    const { props, get } = setup();
    let reject!: (cause: Error) => void;
    get.mockImplementationOnce(() => new Promise((_, fail) => (reject = fail)));
    let finish!: (blob: Blob) => void;
    if (timing === "visible")
      get.mockImplementationOnce(() => new Promise((resolve) => (finish = resolve)));
    render(PhotoLoupe, { ...props, items: [] });
    await waitFor(() => expect(reject).toBeTypeOf("function"));
    if (timing === "visible") {
      reject(new Error("Grid failed"));
      await screen.findByText("Grid failed");
      await waitFor(() => expect(finish).toBeTypeOf("function"));
      expect(screen.getByText("Grid failed")).toBeTruthy();
      finish(new Blob(["synthetic-fit"]));
    }
    await screen.findByText("Fit preview");
    if (timing === "delayed") {
      reject(new Error("Grid failed"));
      await new Promise((resolve) => setTimeout(resolve, 0));
      await tick();
    }
    expect(screen.queryByRole("alert")).toBeNull();
  },
);

it.each(["generation", "preparation"])("reloads a fit whose %s returns 404", async (stage) => {
  const { props, get, preview } = setup();
  props.photo.previews.fit = { state: "ready", generation_id: "old-fit" };
  preview.mockResolvedValue(props.photo.previews.fit);
  get.mockImplementation(async (_, generation) => {
    if (generation === "old-fit") throw new APIError("Preview unavailable", 404, "not_found");
    return new Blob(["synthetic"]);
  });
  if (stage === "preparation") {
    props.photo.previews.fit = { state: "missing" };
    preview.mockRejectedValue(new APIError("Preview unavailable", 404, "not_found"));
  }
  const onreload = vi.fn();
  render(PhotoLoupe, { ...props, items: [], onreload });
  await screen.findByText("Preview unavailable");
  expect(screen.queryByRole("button", { name: "Retry preview" })).toBeNull();
  await fireEvent.click(screen.getByRole("button", { name: "Reload photo" }));
  expect(onreload).toHaveBeenCalledOnce();
});

it.each(["success", "failure", "terminal", "fit-first"] as const)(
  "clears preview failures on successful original recovery after %s",
  async (outcome) => {
    const { props, preview } = setup();
    let finish!: (slot: { state: "ready" | "failed"; generation_id?: string }) => void,
      reject!: (cause: Error) => void;
    preview.mockImplementationOnce(
      () =>
        new Promise((resolve, fail) => {
          finish = resolve;
          reject = fail;
        }),
    );
    const original = vi.spyOn(props.photos, "original");
    if (outcome !== "fit-first") original.mockRejectedValueOnce(new Error("Original failed"));
    original.mockResolvedValueOnce("blob:original");
    render(PhotoLoupe, { ...props, items: [] });
    await screen.findByText("Grid preview");
    await waitFor(() => expect(finish).toBeTypeOf("function"));
    if (outcome === "fit-first") {
      reject(new Error("Fit failed"));
      await screen.findByText("Fit failed");
    } else {
      await fireEvent.click(screen.getByRole("button", { name: "View original" }));
      await screen.findByText("Original failed");
      if (outcome === "failure") reject(new Error("Fit failed"));
      else
        finish(
          outcome === "terminal" ? { state: "failed" } : { state: "ready", generation_id: "fit" },
        );
      await new Promise((resolve) => setTimeout(resolve, 0));
      await tick();
      expect(screen.getByRole("alert").textContent).toBe("Original failed");
      expect(screen.queryByRole("button", { name: "Retry preview" })).toBeNull();
    }
    await fireEvent.click(screen.getByRole("button", { name: "View original" }));
    await screen.findByText("Original");
    expect(screen.queryByRole("alert")).toBeNull();
  },
);

it("replaces a ready filmstrip generation and releases the old thumbnail", async () => {
  const { props, get } = setup();
  const view = render(PhotoLoupe, props);
  const selector = '.filmstrip [data-asset="photo-5"] img';
  await waitFor(() =>
    expect(view.container.querySelector<HTMLImageElement>(selector)?.src).toMatch(/^blob:/),
  );
  const old = view.container.querySelector<HTMLImageElement>(selector)!,
    oldURL = old.src;
  const current = {
    ...props.photo,
    previews: {
      ...props.photo.previews,
      grid: { state: "ready" as const, generation_id: "replacement-grid" },
    },
  };
  await view.rerender({
    ...props,
    photo: current,
    items: props.items.map((item) => (item.asset_id === current.asset_id ? current : item)),
  });
  await waitFor(() =>
    expect(get).toHaveBeenCalledWith(
      current.asset_id,
      "replacement-grid",
      expect.any(AbortSignal),
      false,
    ),
  );
  await waitFor(() => {
    const url = view.container.querySelector<HTMLImageElement>(selector)?.src;
    expect(url).toMatch(/^blob:/);
    expect(url).not.toBe(oldURL);
  });
  expect(old.isConnected).toBe(false);
  expect(URL.revokeObjectURL).toHaveBeenCalledWith(oldURL);
});

it("loads the new photo's large preview after an obsolete original finishes decoding", async () => {
  const { props, preview } = setup();
  let finish!: () => void;
  vi.spyOn(props.photos, "original").mockResolvedValue("blob:original");
  vi.spyOn(HTMLImageElement.prototype, "decode").mockImplementation(function (
    this: HTMLImageElement,
  ) {
    return this.src === "blob:original"
      ? new Promise<void>((resolve) => (finish = resolve))
      : Promise.resolve();
  });
  const view = render(PhotoLoupe, { ...props, items: [] });
  await screen.findByText("Fit preview");
  await fireEvent.click(screen.getByRole("button", { name: "View original" }));
  await waitFor(() => expect(finish).toBeTypeOf("function"));
  await view.rerender({ ...props, photo: props.items[5]!, items: [] });
  await screen.findByText("Fit preview");
  finish();
  await new Promise((resolve) => setTimeout(resolve, 0));
  await tick();
  expect(screen.queryByText("Original")).toBeNull();
  expect(URL.revokeObjectURL).toHaveBeenCalledWith("blob:original");
  await fireEvent.doubleClick(view.container.querySelector(".photo-viewport")!);
  await screen.findByText("Large preview");
  expect(preview).toHaveBeenCalledWith(props.items[5], "large", expect.any(AbortSignal));
});

it.each([
  "Retry navigation",
  "Retry preview",
  "Reload photo",
  "Close photo viewer",
  "View original",
  "Metadata",
  "Next photo",
  "Show Photo 4.jpg",
])("closes with Escape focused on %s while respecting a nested dialog", async (buttonName) => {
  const { props, preview } = setup();
  if (buttonName === "Retry navigation") props.photos.error = "Navigation failed";
  else if (buttonName === "Retry preview" || buttonName === "Reload photo")
    preview.mockRejectedValueOnce(
      buttonName === "Reload photo"
        ? new APIError("Photo changed", 409, "photo_display_changed")
        : new Error("Preview failed"),
    );
  render(PhotoLoupe, { ...props, items: props.items });
  const button = (await screen.findAllByRole("button", { name: buttonName })).at(-1)!;
  button.focus();
  expect(document.activeElement).toBe(button);
  const nested = document.createElement("div");
  nested.setAttribute("role", "dialog");
  nested.setAttribute("aria-modal", "true");
  screen.getByRole("dialog").append(nested);
  await fireEvent.keyDown(button, { key: "Escape" });
  expect(props.onclose).not.toHaveBeenCalled();
  nested.remove();
  await fireEvent.keyDown(button, { key: "Escape" });
  expect(props.onclose).toHaveBeenCalledOnce();
});

it("retries a failed rail fetch without navigating", async () => {
  const { props, get } = setup();
  get.mockImplementation(async (_asset, generation) => {
    if (generation === "grid-4") throw new Error("Rail unavailable");
    return new Blob(["synthetic"]);
  });
  const view = render(PhotoLoupe, props);
  const selector = '.filmstrip [data-asset="photo-4"] img';
  const retry = await screen.findByRole("button", { name: "Retry preview for Photo 4.jpg" });
  get.mockResolvedValue(new Blob(["synthetic"]));
  await fireEvent.click(retry);
  await waitFor(() =>
    expect(view.container.querySelector<HTMLImageElement>(selector)?.src).toMatch(/^blob:/),
  );
  expect(get).toHaveBeenCalledWith("photo-4", "grid-4", expect.any(AbortSignal), true, undefined);
  expect(props.onchoose).not.toHaveBeenCalled();
  const button = view.container.querySelector<HTMLButtonElement>(
    '.filmstrip [data-asset="photo-4"] .photo-image',
  )!;
  expect(document.activeElement).toBe(button);
});

it("starts details open, closes with Metadata and opens with I", async () => {
  const { props } = setup();
  render(PhotoLoupe, props);
  expect(screen.getByRole("complementary", { name: "Photo details" })).toBeTruthy();
  await fireEvent.click(screen.getByRole("button", { name: "Metadata" }));
  expect(screen.queryByRole("complementary", { name: "Photo details" })).toBeNull();
  await fireEvent.keyDown(screen.getByRole("dialog"), { key: "i" });
  expect(screen.getByRole("complementary", { name: "Photo details" })).toBeTruthy();
});

it("hides an unreadable capture time when the file modified time placed the photo", async () => {
  const { props } = setup();
  props.photo.capture_time = "0000-01-01";
  props.photo.file_modified_time = "2023-11-04T18:22:03Z";
  render(PhotoLoupe, props);
  expect(screen.getByText("File modified")).toBeTruthy();
  expect(screen.getByText("2023-11-04 18:22 UTC")).toBeTruthy();
  expect(screen.queryByText("Captured")).toBeNull();
});

it("shows the capture time and no file modified time for a photo placed by EXIF", async () => {
  const { props } = setup();
  props.photo.capture_time = "2023-11-04T18:22:03";
  props.photo.file_modified_time = null;
  render(PhotoLoupe, props);
  expect(screen.getByText("Captured")).toBeTruthy();
  expect(screen.getByText(formatDate("2023-11-04T18:22:00Z", "UTC"))).toBeTruthy();
  expect(screen.queryByText("File modified")).toBeNull();
});

async function regionImageSetup(minimumRegionDrag = true) {
  setup();
  vi.spyOn(HTMLElement.prototype, "clientWidth", "get").mockReturnValue(1000);
  vi.spyOn(HTMLElement.prototype, "clientHeight", "get").mockReturnValue(400);
  const onregion = vi.fn();
  const component = render(PhotoLoupeImage, {
    url: "blob:synthetic",
    name: "Portrait",
    view: { scale: 1, x: 0.5, y: 0.5, actual: false },
    onzoom: vi.fn(),
    onmove: vi.fn(),
    regionMode: true,
    minimumRegionDrag,
    onregion,
    faces: [{ id: "face-a", label: "Ada", box: { x: 0.2, y: 0.3, width: 0.2, height: 0.2 } }],
  });
  const viewport = component.container.querySelector<HTMLElement>(".photo-viewport")!;
  viewport.setPointerCapture = vi.fn();
  vi.spyOn(viewport, "getBoundingClientRect").mockReturnValue({
    x: 0,
    y: 0,
    left: 0,
    top: 0,
    right: 1000,
    bottom: 400,
    width: 1000,
    height: 400,
    toJSON: vi.fn(),
  });
  const image = screen.getByRole("img", { name: "Portrait" });
  Object.defineProperty(image, "naturalWidth", { value: 1000 });
  Object.defineProperty(image, "naturalHeight", { value: 800 });
  await fireEvent.load(image);
  return { component, viewport, onregion };
}

it.each(["drag and cancel", "minimum click", "default click", "tiny drag"])(
  "maps pointer gestures to a region: %s",
  async (gesture) => {
    const minimumRegionDrag = gesture !== "default click";
    const { component, viewport, onregion } = await regionImageSetup(minimumRegionDrag);
    if (gesture === "drag and cancel") {
      const position = screen.getByRole("button", { name: "Position closeup on Portrait" });
      for (const [type, x, y] of [
        ["pointerdown", 500, 200],
        ["pointerup", 600, 280],
      ] as const)
        await fireEvent(position, new MouseEvent(type, { clientX: x, clientY: y, bubbles: true }));
      expect(onregion).toHaveBeenCalledOnce();
      expect(onregion).toHaveBeenCalledWith({
        x: 0.6,
        y: 0.6,
        width: expect.closeTo(0.2, 8),
        height: expect.closeTo(0.2, 8),
      });
      onregion.mockClear();
      await fireEvent(
        viewport,
        new MouseEvent("pointerdown", { clientX: 500, clientY: 200, bubbles: true }),
      );
      await component.rerender({ regionMode: false });
      await fireEvent(
        viewport,
        new MouseEvent("pointerup", { clientX: 600, clientY: 280, bubbles: true }),
      );
      expect(onregion).not.toHaveBeenCalled();
      await component.rerender({ regionMode: true });
      await fireEvent(
        viewport,
        new MouseEvent("pointerup", { clientX: 600, clientY: 280, bubbles: true }),
      );
      expect(onregion).not.toHaveBeenCalled();
      return;
    }
    if (gesture === "tiny drag") {
      await component.rerender({ view: { scale: 8, x: 0.5, y: 0.5, actual: false } });
      for (const [type, x, y] of [
        ["pointerdown", 500, 200],
        ["pointerup", 520, 212],
      ] as const)
        await fireEvent(viewport, new MouseEvent(type, { clientX: x, clientY: y, bubbles: true }));
      expect(onregion).toHaveBeenCalledWith({
        x: 0.5025,
        y: expect.closeTo(0.501875, 8),
        width: expect.closeTo(0.005, 8),
        height: expect.closeTo(0.00375, 8),
      });
    } else {
      const position = screen.getByRole("button", { name: "Position closeup on Portrait" });
      for (const [type, x, y] of [
        ["pointerdown", 500, 200],
        ["pointerup", 501, 201],
      ] as const)
        await fireEvent(position, new MouseEvent(type, { clientX: x, clientY: y, bubbles: true }));
      if (minimumRegionDrag) expect(onregion).not.toHaveBeenCalled();
      else
        expect(onregion).toHaveBeenCalledWith({ x: 0.501, y: 0.50125, width: 0.15, height: 0.15 });
    }
  },
);

it("scales region markers and face labels with the image", async () => {
  const { component } = await regionImageSetup();
  const position = screen.getByRole("button", { name: "Position closeup on Portrait" });
  await component.rerender({ view: { scale: 1, x: 0.5, y: 0.5, actual: false } });
  await fireEvent.keyDown(position, { key: "ArrowLeft" });
  const marker = component.container.querySelector<HTMLElement>(".keyboard-region")!;
  expect(marker.style.left).toBe("475px");
  expect(marker.style.top).toBe("200px");
  expect(marker.style.width).toBe("75px");
  expect(marker.style.height).toBe("60px");
  await component.rerender({ view: { scale: 8, x: 0.5, y: 0.5, actual: false } });
  expect(component.container.querySelector<HTMLElement>(".face-box span")!.style.transform).toBe(
    "scale(0.125)",
  );
  expect(component.container.querySelector<HTMLElement>(".face-box")!.style.width).toBe("20%");
});

it("hides face boxes while a different photo version is displayed", async () => {
  const { props } = setup();
  props.faces.faces = [photoFace({ content_version_id: props.photo.content_version_id })];
  vi.spyOn(HTMLElement.prototype, "clientWidth", "get").mockReturnValue(1000);
  vi.spyOn(HTMLElement.prototype, "clientHeight", "get").mockReturnValue(800);
  const view = render(PhotoLoupe, { ...props, items: [] });
  await screen.findByText("Fit preview");
  const image = await screen.findByRole("img", { name: "Photo 5.jpg" });
  Object.defineProperty(image, "naturalWidth", { value: 1000 });
  Object.defineProperty(image, "naturalHeight", { value: 800 });
  await fireEvent.load(image);
  await waitFor(() => expect(view.container.querySelectorAll(".face-box").length).toBe(1));
  await view.rerender({ ...props, photo: { ...props.photo, content_version_id: "next-version" } });
  const next = await waitFor(() => {
    const replacement = view.container.querySelector<HTMLImageElement>(".photo-viewport img");
    expect(replacement).not.toBeNull();
    expect(replacement).not.toBe(image);
    return replacement!;
  });
  Object.defineProperty(next, "naturalWidth", { value: 1000 });
  Object.defineProperty(next, "naturalHeight", { value: 800 });
  await fireEvent.load(next);
  expect(view.container.querySelectorAll(".face-box")).toHaveLength(0);
});

it("ignores Escape while a face is saving, as Cancel face does", async () => {
  const { props } = setup();
  let finish!: (saved: boolean) => void;
  vi.spyOn(props.faces, "add").mockImplementation(() => {
    props.faces.busy = true;
    return new Promise<boolean>((resolve) => (finish = resolve));
  });
  const { container } = render(PhotoLoupe, props);
  await screen.findByText("Fit preview");
  const image = container.querySelector<HTMLImageElement>(".photo-viewport img")!;
  Object.defineProperty(image, "naturalWidth", { value: 1000 });
  Object.defineProperty(image, "naturalHeight", { value: 800 });
  await fireEvent.load(image);
  await fireEvent.click(await screen.findByRole("button", { name: "Add face" }));
  const placement = screen.getByRole("button", { name: "Position face on Photo 5.jpg" });
  await fireEvent.click(placement);
  expect(props.faces.busy).toBe(true);
  expect(screen.getByRole("button", { name: "Cancel face" })).toHaveProperty("disabled", true);
  await fireEvent.keyDown(placement, { key: "Escape" });
  await fireEvent.keyDown(placement.closest(".photo-loupe")!, { key: "Escape" });
  expect(screen.getByRole("button", { name: "Cancel face" })).toBeTruthy();
  expect(props.onclose).not.toHaveBeenCalled();
  props.faces.busy = false;
  finish(false);
  await tick();
  await fireEvent.keyDown(placement, { key: "Escape" });
  expect(screen.getByRole("button", { name: "Add face" })).toBeTruthy();
  // Holding the key does not go on to close the viewer.
  const viewer = container.querySelector(".photo-loupe")!;
  await fireEvent.keyDown(viewer, { key: "Escape", repeat: true });
  expect(props.onclose).not.toHaveBeenCalled();
  await fireEvent.keyDown(viewer, { key: "Escape" });
  expect(props.onclose).toHaveBeenCalledOnce();
});
