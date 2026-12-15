import { afterEach, beforeEach, expect, it, vi } from "vite-plus/test";
import { cleanup, render, waitFor } from "@testing-library/svelte";
import { tick } from "svelte";
import PhotoGrid from "./PhotoGrid.svelte";
import { createPhotoChunks, createPhotoGrouper, groupPhotos } from "./photoGrid.js";
import { photo, photoTimelineCounts } from "./photo-test-fixtures.js";
import { PhotoPreviewCache } from "./photoPreviewCache.js";

beforeEach(() => {
  vi.stubGlobal(
    "ResizeObserver",
    class {
      observe() {}
      unobserve() {}
      disconnect() {}
    },
  );
  vi.spyOn(HTMLElement.prototype, "clientWidth", "get").mockReturnValue(1000);
  vi.spyOn(HTMLElement.prototype, "clientHeight", "get").mockReturnValue(400);
});
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

it.each([false, true])(
  "keeps settled empty dates hidden during refresh and shows fresh counts, narrow=%s",
  async (narrow) => {
    const cache = new PhotoPreviewCache("scoped", vi.fn());
    const view = render(PhotoGrid, {
      groups: [],
      loadedItems: [],
      narrow,
      timelineLoading: true,
      cache,
      selectedIDs: new Set<string>(),
      targetRowHeight: 200,
      loading: false,
      onselect: vi.fn(),
      oncheck: vi.fn(),
      onopen: vi.fn(),
      onjump: vi.fn(),
      onloadmore: vi.fn(),
    });
    expect(view.getByText(narrow ? "Loading dates…" : "Loading…")).toBeTruthy();

    await view.rerender({ timeline: photoTimelineCounts([]).facets[0], timelineLoading: false });
    expect(view.queryAllByRole("status")).toHaveLength(0);
    expect(view.queryByRole("navigation", { name: "Timeline" })).toBeNull();
    await view.rerender({ timelineLoading: true });
    expect(view.queryAllByRole("status")).toHaveLength(0);
    expect(view.queryByRole("navigation", { name: "Timeline" })).toBeNull();

    await view.rerender({
      timeline: photoTimelineCounts([["2025-07-01", 1]]).facets[0],
      timelineLoading: false,
    });
    if (narrow)
      expect(view.getByRole("combobox", { name: "Jump to date: Jump to date" })).toBeTruthy();
    else expect(view.getByRole("button", { name: "2025, 1 photo" })).toBeTruthy();

    await view.rerender({ timeline: undefined, timelineLoading: true });
    expect(view.getByText(narrow ? "Loading dates…" : "Loading…")).toBeTruthy();
    await cache.dispose();
  },
);

it("keeps a pending date jump aligned after density changes while loading", async () => {
  const rows = [photo(1, "2025-07-01T12:00:00Z"), photo(2, "2025-05-01T12:00:00Z")];
  const grouper = createPhotoGrouper();
  const expanded = new Set<string>();
  const cache = new PhotoPreviewCache("scoped", vi.fn());
  const onloadmore = vi.fn();
  const view = render(PhotoGrid, {
    ...grouper.sync(rows, "months", expanded),
    loadedItems: rows,
    cache,
    selectedIDs: new Set<string>(),
    targetRowHeight: 200,
    loading: false,
    more: true,
    seek: "2025-06",
    onselect: vi.fn(),
    oncheck: vi.fn(),
    onopen: vi.fn(),
    onloadmore,
  });
  await waitFor(() => expect(onloadmore).toHaveBeenCalled());
  expect(view.getByTestId("photo-scroll").scrollTop).toBe(0);

  await view.rerender({ loading: true });
  await view.rerender({ targetRowHeight: 100 });
  const appended = [...rows, photo(3, "2025-04-01T12:00:00Z")];
  await view.rerender({
    ...grouper.sync(appended, "months", expanded, rows),
    loadedItems: appended,
    appendedFrom: rows,
    loading: false,
    more: false,
  });

  // June is absent, so fall back to May after July's 56px heading and 100px row.
  expect(view.getByTestId("photo-scroll").scrollTop).toBe(156);
  await cache.dispose();
});

it("keeps the scroll position the user chose while a date jump is pending", async () => {
  const rows = Array.from({ length: 40 }, (_, id) =>
    photo(id, new Date(Date.UTC(2025, 6, 1) - id * 86_400_000 * 20).toISOString()),
  );
  const grouper = createPhotoGrouper();
  const cache = new PhotoPreviewCache("scoped", vi.fn());
  let bound = 50;
  const previous = 50;
  const oncanceljump = vi.fn(() => {
    bound = previous;
  });
  const view = render(PhotoGrid, {
    ...grouper.sync(rows, "months", new Set<string>()),
    loadedItems: rows,
    cache,
    selectedIDs: new Set<string>(),
    targetRowHeight: 200,
    loading: false,
    seek: "2020-01",
    more: true,
    onselect: vi.fn(),
    oncheck: vi.fn(),
    onopen: vi.fn(),
    onloadmore: vi.fn(),
    oncanceljump,
    get scrollTop() {
      return bound;
    },
    set scrollTop(value: number) {
      bound = value;
    },
  });
  const scroll = view.getByTestId("photo-scroll");
  await waitFor(() => expect(scroll.scrollTop).toBe(previous));
  scroll.scrollTop = 400;
  scroll.dispatchEvent(new Event("scroll"));
  await tick();
  expect(oncanceljump).toHaveBeenCalled();
  expect(bound).toBe(400);
  expect(scroll.scrollTop).toBe(400);
  await cache.dispose();
});

it("keeps mounted sections bounded while appending to 50,000 capture sessions", async () => {
  const rows = Array.from({ length: 100_000 }, (_, id) =>
    photo(id, new Date(Date.UTC(2025, 0, 1) - Math.floor(id / 2) * 5 * 3600_000).toISOString()),
  );
  const grouper = createPhotoGrouper(),
    expanded = new Set<string>();
  const cache = new PhotoPreviewCache("scoped", vi.fn());
  const source = rows.slice();
  const initial = grouper.sync(source, "sessions", expanded);
  const props = {
    ...initial,
    loadedItems: source,
    cache,
    selectedIDs: new Set<string>(),
    targetRowHeight: 200,
    loading: false,
    onselect: vi.fn(),
    oncheck: vi.fn(),
    onopen: vi.fn(),
    onloadmore: vi.fn(),
  };
  const view = render(PhotoGrid, props);
  await tick();
  expect(document.querySelectorAll("[data-month]").length).toBeLessThan(12);
  rows.push(...Array.from({ length: 250 }, (_, i) => photo(100_000 + i, "1990-01-01T00:00:00Z")));
  const current = rows.slice();
  await view.rerender({
    ...grouper.sync(current, "sessions", expanded, source),
    appendedFrom: source,
    loadedItems: current,
  });
  expect(document.querySelectorAll("[data-month]").length).toBeLessThan(12);
  await waitFor(() => expect(document.querySelector('[data-asset="photo-0"]')).toBeTruthy());
  await view.rerender({ scrollTop: 12_800_000 });
  expect(document.querySelectorAll("[data-month]").length).toBeLessThan(12);
  expect(document.querySelector('[data-asset="photo-100000"]')).toBeTruthy();
  await cache.dispose();
});

it("ignores a stale anchor index after its photo moves to another group", async () => {
  let laidOut: ReturnType<ReturnType<typeof createPhotoChunks>>["chunks"] = [];
  vi.spyOn(HTMLElement.prototype, "getBoundingClientRect").mockImplementation(function (
    this: HTMLElement,
  ) {
    const cell = this.closest<HTMLElement>(".cell"),
      section = this.closest<HTMLElement>("[data-month]");
    const scroll = this.closest<HTMLElement>(".photo-scroll");
    return cell && scroll
      ? new DOMRect(
          0,
          (laidOut.find((chunk) => chunk.group.key === section?.dataset.month)?.offset ?? 0) +
            Number.parseFloat(cell.style.top) +
            56 -
            scroll.scrollTop,
          100,
          Number.parseFloat(cell.style.height),
        )
      : new DOMRect(0, 0, 1000, 400);
  });
  const rows = Array.from({ length: 30 }, (_, id) => photo(id, "2025-06-01T12:00:00Z"));
  const cache = new PhotoPreviewCache("scoped", vi.fn());
  const view = render(PhotoGrid, {
    groups: groupPhotos(rows, "months"),
    loadedItems: rows,
    cache,
    selectedIDs: new Set<string>(),
    targetRowHeight: 200,
    loading: false,
    onselect: vi.fn(),
    oncheck: vi.fn(),
    onopen: vi.fn(),
    onloadmore: vi.fn(),
  });
  await tick();
  await waitFor(() => expect(document.querySelector('[data-asset="photo-0"]')).toBeTruthy());
  laidOut = createPhotoChunks()(groupPhotos(rows, "months"), 1000, 200).chunks;
  const restore = view.component.preservePosition();
  const changed = rows.map((row, i) =>
    i === 0 ? { ...row, capture_time: "2025-05-01T12:00:00Z" } : row,
  );
  laidOut = createPhotoChunks()(groupPhotos(changed, "months"), 1000, 200).chunks;
  await view.rerender({ groups: groupPhotos(changed, "months"), loadedItems: changed });
  await restore();
  expect(view.getByTestId("photo-scroll").scrollTop).toBeGreaterThan(0);
  const anchor = document.querySelector<HTMLElement>('[data-asset="photo-0"]')!;
  expect(anchor.getBoundingClientRect().top).toBe(56);
  await cache.dispose();
});
