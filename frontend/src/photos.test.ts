import { tick } from "svelte";
import { observeSelectionSize } from "./test/selection-observer.svelte.js";
import { waitFor } from "@testing-library/svelte";
import { afterEach, beforeEach, describe, expect, it, vi } from "vite-plus/test";
import { HiddenAccess } from "./hiddenAccess.svelte.js";
import { APIError } from "./api-transport.js";
import * as download from "./download.js";
import * as api from "./generated/docbank.js";
import {
  Photos,
  lookupPhotoRows,
  loadDensity,
  photoQuery,
  mapPhotoLimit,
  type PhotoRow,
} from "./photos.svelte.js";
import {
  photo,
  photoTimelineCounts,
  stubPhotoTimeline,
  stubDeferredPhotoFetch,
  preparedPhoto,
  mapPhoto,
  savedSmartSet as savedSmartSetFixture,
} from "./photo-test-fixtures.js";
import type { Query } from "./query.js";
import * as snapshots from "./snapshots.js";
import { parseQuery, queryFingerprint } from "./query.js";

beforeEach(() => {
  stubPhotoTimeline();
});

afterEach(() => {
  vi.useRealTimers();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
  localStorage.clear();
});
const response = (
  items: PhotoRow[],
  cursor?: string,
  mapProjection = items.some((row) => !("content_version_id" in row)),
) =>
  new Response(
    JSON.stringify({
      ...(mapProjection ? { items: [], map_items: items } : { items }),
      total: 3,
      next_cursor: cursor,
    }),
  );
const stubPhotoFetch = (
  fetcher: (url: string, init: RequestInit) => Promise<Response>,
  facets: unknown[] = [],
) =>
  vi.stubGlobal("fetch", (url: string, init: RequestInit) =>
    url.endsWith("/photos/assets/query") && JSON.parse(init.body as string).facets?.length
      ? Promise.resolve(new Response(JSON.stringify({ facets })))
      : fetcher(url, init),
  );
const savedSmartSet = async (revision = 1, id = "00000000-0000-4000-8000-000000000001") => {
  const payload = parseQuery(
    '{"syntax":"advanced","text":"rating:5","filters":{"kinds":["photo","video"]},"sort":{"field":"name","direction":"asc"}}',
  );
  return savedSmartSetFixture(payload, await queryFingerprint(payload), { id, revision });
};
const savedSmartSetResponse = (saved: { revision: number }) =>
  Response.json(saved, { headers: { ETag: `"${saved.revision}"` } });

it("moves compare backward locally after its next page fails, then retries that page", async () => {
  const fetcher = vi
    .fn()
    .mockResolvedValueOnce(Response.json({ detail: "Unavailable" }, { status: 503 }))
    .mockResolvedValue(Response.json({ items: [photo(4)], total: 4 }));
  stubPhotoFetch(fetcher);
  const photos = new Photos("scoped", vi.fn());
  photos.items = [photo(1), photo(2), photo(3)];
  photos.started = true;
  photos.cursor = "next";
  const group = ["photo-2", "photo-3"];
  expect(await photos.moveGroup(group, 1)).toEqual({ status: "failed", error: "Unavailable" });
  expect(await photos.moveGroup(group, -1)).toEqual({
    status: "moved",
    ids: ["photo-1", "photo-2"],
  });
  expect(fetcher).toHaveBeenCalledOnce();
  expect(await photos.moveGroup(group, 1)).toEqual({
    status: "moved",
    ids: ["photo-3", "photo-4"],
  });
  expect(fetcher).toHaveBeenCalledTimes(2);
  expect(JSON.parse(fetcher.mock.calls[1]![1].body).cursor).toBe("next");
  photos.dispose();
});

it("waits for a live replacement at the page boundary, then loads its continuation", async () => {
  const rows = [photo(1), photo(2), photo(3)];
  let finish!: (response: Response) => void;
  let first = true;
  stubPhotoFetch(async (_url, init) => {
    const cursor = JSON.parse(String(init.body)).cursor;
    if (cursor === "after-refresh") return Response.json({ items: [photo(4)], total: 4 });
    if (first) {
      first = false;
      return new Promise<Response>((resolve) => (finish = resolve));
    }
    return Response.json({ items: rows, total: 4 });
  });
  const photos = new Photos("scoped", vi.fn());
  photos.items = rows;
  photos.started = true;
  photos.cursor = "next";
  const refreshing = photos.refresh(undefined, true);
  await waitFor(() => expect(finish).toBeDefined());
  const moving = photos.moveGroup(["photo-2", "photo-3"], 1);
  finish(Response.json({ items: rows, total: 4, next_cursor: "after-refresh" }));
  await refreshing;
  expect(await moving).toEqual({ status: "moved", ids: ["photo-3", "photo-4"] });
  photos.dispose();
});

it.each(["timeline", "counts"])(
  "fails a live refresh when its %s read fails, so the watcher retries it",
  async (read) => {
    let failing = false;
    let countsFailures = 0;
    vi.spyOn(snapshots, "fetchPhotoTimeline").mockImplementation(async () => {
      if (failing && read === "timeline") throw new Error("Timeline down");
      return photoTimelineCounts();
    });
    vi.stubGlobal("fetch", (_url: string, init: RequestInit) => {
      if (failing && read === "counts" && JSON.parse(String(init.body)).facets?.length) {
        countsFailures++;
        return Promise.resolve(Response.json({ detail: "Counts down" }, { status: 503 }));
      }
      return Promise.resolve(Response.json({ items: [photo(1)], total: 1, facets: [] }));
    });
    const photos = new Photos("scoped", vi.fn());
    await photos.refresh();
    // Counts load only while Filters is open.
    photos.filtersOpen = true;
    failing = true;
    await expect(photos.refresh(undefined, true)).rejects.toThrow(/down/i);
    expect(countsFailures > 0).toBe(read === "counts");
    failing = false;
    await expect(photos.refresh(undefined, true)).resolves.toBe(true);
    photos.dispose();
  },
);

it("blocks controls for the sorted reload that replaces a live refresh", async () => {
  const pending: ((response: Response) => void)[] = [];
  vi.stubGlobal("fetch", () => new Promise<Response>((resolve) => pending.push(resolve)));
  const photos = new Photos("scoped", vi.fn());
  photos.items = [photo(1)];
  photos.started = true;
  void photos.refresh(undefined, true);
  await waitFor(() => expect(pending).toHaveLength(1));
  expect(photos.blocking).toBe(false);
  void photos.setSort({ field: "capture_time", direction: "desc" });
  await waitFor(() => expect(pending).toHaveLength(2));
  expect(photos.blocking).toBe(true);
  photos.dispose();
});

it("keeps a refused query error after a successful live refresh", async () => {
  const fetcher = vi
    .fn()
    .mockImplementation(async () => Response.json({ items: [photo(1)], total: 1 }));
  stubPhotoFetch(fetcher);
  const photos = new Photos("scoped", vi.fn());
  await photos.setQuery({ ...photoQuery, text: "river" });
  fetcher.mockClear();
  await photos.setQuery({ ...photoQuery, text: "x".repeat(8193) });
  expect(photos.error).toBe("query text exceeds 8192 Unicode scalars");
  expect(fetcher).not.toHaveBeenCalled();
  await expect(photos.refresh(undefined, true)).resolves.toBe(true);
  expect(JSON.parse(fetcher.mock.calls[0]![1].body).query.text).toBe("river");
  expect(photos.items.map((item) => item.asset_id)).toEqual(["photo-1"]);
  expect(photos.error).toBe("query text exceeds 8192 Unicode scalars");
  photos.dispose();
});

it("resumes a failed live refresh from its staged pages when nothing new has arrived", async () => {
  const cursors: (string | undefined)[] = [];
  let failNext = true;
  stubPhotoFetch(async (_url, init) => {
    const body = JSON.parse(String(init.body));
    if (body.filters?.asset_ids || body.query?.filters?.asset_ids)
      return Response.json({ items: [photo(1), photo(2), photo(3)], total: 3 });
    cursors.push(body.cursor);
    if (!body.cursor)
      return Response.json({ items: [photo(1), photo(2)], total: 3, next_cursor: "p2" });
    if (failNext) {
      failNext = false;
      return Response.json({ detail: "Down" }, { status: 503 });
    }
    return Response.json({ items: [photo(3)], total: 3 });
  });
  const photos = new Photos("scoped", vi.fn());
  photos.items = [photo(1), photo(2), photo(3)];
  photos.started = true;
  await expect(photos.refresh(undefined, true)).rejects.toThrow("Down");
  photos.resumeStaged = true;
  await expect(photos.refresh(undefined, true)).resolves.toBe(true);
  expect(cursors).toEqual([undefined, "p2", "p2"]);
  photos.dispose();
});

it.each(["replacement", "stalled continuation"])(
  "reports a missing compare member after %s",
  async (mode) => {
    const replacing = mode === "replacement";
    const fetcher = vi.fn();
    if (replacing)
      fetcher.mockResolvedValueOnce(Response.json({ code: "cursor_expired" }, { status: 410 }));
    fetcher.mockResolvedValue(
      response(
        replacing ? [photo(1), photo(3)] : [photo(1), photo(2)],
        replacing ? undefined : "same",
      ),
    );
    stubPhotoFetch(fetcher);
    const photos = new Photos("scoped", vi.fn());
    photos.items = [photo(1), photo(2)];
    photos.started = true;
    photos.cursor = replacing ? "expired" : "same";
    if (replacing) await photos.loadMore();
    expect(await photos.moveGroup(["photo-1", replacing ? "photo-2" : "photo-3"], 1)).toEqual({
      status: "failed",
      error: "A compared photo is no longer in this query. Exit compare and select photos again.",
    });
    expect(fetcher).toHaveBeenCalledTimes(replacing ? 2 : 1);
    photos.dispose();
  },
);

it.each([-1, 1] as const)(
  "replaces an expired cursor and retries compare direction %s atomically",
  async (direction) => {
    const rows = [photo(1), photo(2), photo(3), photo(4)];
    const cursors: (string | undefined)[] = [];
    stubPhotoFetch(async (_url, init) => {
      const cursor = JSON.parse(String(init.body)).cursor;
      cursors.push(cursor);
      if (cursor === "expired")
        return Response.json({ code: "cursor_expired", detail: "Cursor expired" }, { status: 410 });
      if (!cursor)
        return Response.json({ items: [rows[0]], total: 4, next_cursor: "replacement-2" });
      if (cursor === "replacement-2")
        return Response.json({ items: [rows[1]], total: 4, next_cursor: "replacement-3" });
      if (cursor === "replacement-3")
        return Response.json({ items: [rows[2]], total: 4, next_cursor: "replacement-4" });
      return Response.json({ items: [rows[3]], total: 4 });
    });
    const photos = new Photos("scoped", vi.fn());
    photos.items = rows.slice(0, 2);
    photos.started = true;
    photos.cursor = "expired";
    const group = ["photo-2", "photo-3"];
    expect(await photos.moveGroup(group, direction)).toMatchObject({ status: "failed" });
    expect(photos.items.map((item) => item.asset_id)).toEqual(["photo-1", "photo-2"]);
    expect(await photos.moveGroup(group, direction)).toEqual({
      status: "moved",
      ids: direction > 0 ? ["photo-3", "photo-4"] : ["photo-1", "photo-2"],
    });
    expect(cursors).toEqual(
      direction > 0
        ? ["expired", undefined, "replacement-2", "replacement-3", "replacement-4"]
        : ["expired", undefined, "replacement-2", "replacement-3"],
    );
    photos.dispose();
  },
);

it("keeps Library continuation totals without a page timeout", async () => {
  const timeout = vi.spyOn(AbortSignal, "timeout");
  const fetcher = vi
    .fn()
    .mockResolvedValueOnce(Response.json({ items: [photo(1)], total: 2, next_cursor: "next" }))
    .mockResolvedValueOnce(Response.json({ items: [photo(2)], total: 2 }));
  stubPhotoFetch(fetcher);
  const photos = new Photos("scoped", vi.fn());
  await photos.loadMore();
  expect(photos.total).toBe(2);
  await photos.loadMore();
  expect(photos.total).toBe(2);
  expect(timeout).not.toHaveBeenCalled();
  expect(fetcher.mock.calls.map(([, init]) => JSON.parse(init.body).page_size)).toEqual([250, 250]);
  photos.dispose();
});

it.each([false, true])("loads more after an interrupted refresh, map=%s", async (mapMode) => {
  let finish!: (value: Response) => void;
  const fetcher = vi
    .fn()
    .mockImplementationOnce(() => new Promise((resolve) => (finish = resolve)))
    .mockResolvedValueOnce(response(mapMode ? [mapPhoto(2)] : [photo(2)]));
  stubPhotoFetch(fetcher);
  const photos = new Photos("scoped", vi.fn(), false, photoQuery, {
    projection: mapMode ? "map" : undefined,
  });
  photos.items = mapMode ? [mapPhoto(1)] : [photo(1)];
  photos.started = true;
  photos.cursor = "next";
  const refresh = photos.refresh();
  photos.cancelPending();
  await photos.loadMore();
  finish(response([photo(99)]));
  await refresh;
  expect(JSON.parse(fetcher.mock.calls[1][1].body).cursor).toBe(mapMode ? undefined : "next");
  expect(photos.items.map((row) => row.asset_id)).toEqual(
    mapMode ? ["photo-2"] : ["photo-1", "photo-2"],
  );
  photos.dispose();
});

it("restarts Library paging after an invalid cursor", async () => {
  const fetcher = vi
    .fn()
    .mockResolvedValueOnce(response([photo(1)], "bad"))
    .mockResolvedValueOnce(Response.json({ code: "invalid_photo_cursor" }, { status: 422 }))
    .mockResolvedValueOnce(response([photo(1)], "bad"))
    .mockResolvedValueOnce(response([photo(2)]));
  stubPhotoFetch(fetcher);
  const photos = new Photos("scoped", vi.fn());
  await photos.loadMore();
  await photos.loadMore();
  await photos.retry();
  expect(fetcher.mock.calls.map(([, init]) => JSON.parse(init.body).cursor)).toEqual([
    undefined,
    "bad",
    undefined,
    "bad",
  ]);
  expect(photos.items.map((row) => row.asset_id)).toEqual(["photo-1", "photo-2"]);
  photos.dispose();
});

it("keeps the first Map count and bounds each page", async () => {
  const timeout = vi.spyOn(AbortSignal, "timeout");
  const fetcher = vi
    .fn()
    .mockResolvedValueOnce(
      Response.json({ items: [], map_items: [mapPhoto(1)], total: 2, next_cursor: "next" }),
    )
    .mockResolvedValueOnce(Response.json({ items: [], map_items: [mapPhoto(2)], total: 2 }));
  stubPhotoFetch(fetcher);
  const photos = new Photos("scoped", vi.fn(), false, photoQuery, { projection: "map" });
  await photos.loadMore();
  expect(photos.total).toBe(2);
  expect(timeout.mock.calls).toEqual([[60_000], [60_000]]);
  expect(fetcher.mock.calls.map(([, init]) => JSON.parse(init.body).page_size)).toEqual([
    1000, 1000,
  ]);
  photos.dispose();
});

it("stops Map loadMore and resume at the located photo limit", async () => {
  const fetcher = vi.fn(async (_url: string, init: RequestInit) => {
    const request = JSON.parse(init.body as string);
    const start = Number(request.cursor ?? 0);
    return Response.json({
      items: [],
      map_items: Array.from({ length: 1000 }, (_, index) => mapPhoto(start + index + 1)),
      total: mapPhotoLimit + 1000,
      next_cursor: String(start + 1000),
    });
  });
  stubPhotoFetch(fetcher);
  const photos = new Photos("scoped", vi.fn(), false, photoQuery, { projection: "map" });
  await photos.loadMore();
  expect(photos.items).toHaveLength(mapPhotoLimit);
  expect(photos.items.at(-1)?.asset_id).toBe(`photo-${mapPhotoLimit}`);
  expect(photos.total).toBe(mapPhotoLimit + 1000);
  expect(photos.cursor).toBe(String(mapPhotoLimit));
  expect(photos.mapCapped).toBe(true);
  await photos.loadMore();
  await photos.resume();
  expect(fetcher).toHaveBeenCalledTimes(20);
  photos.dispose();
});

it.each(["initial", "refresh", "expiry"])(
  "bounds Map requests with duplicate rows and retains partial pages, %s",
  async (mode) => {
    const cursors: (string | undefined)[] = [];
    const fetcher = vi.fn(async (_url: string, init: RequestInit) => {
      const request = JSON.parse(init.body as string);
      if (request.cursor === "expired")
        return Response.json({ code: "cursor_expired" }, { status: 410 });
      cursors.push(request.cursor);
      const start = Number(request.cursor ?? 0);
      const rows = Array.from({ length: 1000 }, (_, index) => mapPhoto(start + index + 1));
      if (start === 1000) rows[0] = mapPhoto(1);
      return Response.json({
        items: [],
        map_items: rows,
        total: mapPhotoLimit + 2000,
        next_cursor: String(start + 1000),
      });
    });
    stubPhotoFetch(fetcher);
    const photos = new Photos("scoped", vi.fn(), false, photoQuery, { projection: "map" });
    if (mode !== "initial") {
      photos.items = [mapPhoto(99_999)];
      photos.started = true;
    }
    if (mode === "refresh") await photos.refresh();
    else if (mode === "expiry") {
      photos.cursor = "expired";
      await photos.loadMore();
      await photos.retry();
    } else await photos.loadMore();
    expect(cursors).toHaveLength(20);
    expect(photos.items).toHaveLength(mapPhotoLimit - 1);
    expect(photos.cursor).toBe(String(mapPhotoLimit));
    await photos.resume();
    expect(photos.items).toHaveLength(mapPhotoLimit);
    expect(photos.items.at(-1)?.asset_id).toBe(`photo-${mapPhotoLimit + 1}`);
    expect(photos.cursor).toBe(String(mapPhotoLimit));
    photos.items = photos.items.slice(1);
    await photos.resume();
    expect(photos.items).toHaveLength(mapPhotoLimit);
    expect(photos.items.at(-1)?.asset_id).toBe(`photo-${mapPhotoLimit + 2}`);
    expect(cursors.slice(-2)).toEqual([String(mapPhotoLimit), String(mapPhotoLimit)]);
    photos.dispose();
  },
);

it.each(["trash", "hide"])(
  "refills a capped Map with 20,001 located photos after confirmed %s",
  async (action) => {
    const fetcher = vi.fn(async (url: string, init: RequestInit) => {
      if (!url.endsWith("/query")) return Response.json({ id: "photo-1", revision: 2 });
      const request = JSON.parse(init.body as string);
      const start = Number(request.cursor ?? 0);
      const count = Math.min(request.page_size, mapPhotoLimit + 1 - start);
      return Response.json({
        items: [],
        map_items: Array.from({ length: count }, (_, index) => mapPhoto(start + index + 1)),
        total: mapPhotoLimit + 1,
        next_cursor: start + count <= mapPhotoLimit ? String(start + count) : undefined,
      });
    });
    stubPhotoFetch(fetcher);
    const photos = new Photos("scoped", vi.fn(), false, photoQuery, { projection: "map" });
    await photos.loadMore();
    expect(photos.items).toHaveLength(mapPhotoLimit);
    expect(photos.cursor).toBe(String(mapPhotoLimit));
    expect(photos.mapCapped).toBe(true);
    photos.selectLoaded(["photo-1"]);
    if (action === "trash") expect(await photos.trashSelected()).toBe(true);
    else await photos.setHidden("photo-1");
    await vi.waitFor(() => expect(photos.loading).toBe(false));
    expect(photos.items).toHaveLength(mapPhotoLimit);
    expect(photos.items[0].asset_id).toBe("photo-2");
    expect(photos.items.at(-1)?.asset_id).toBe(`photo-${mapPhotoLimit + 1}`);
    expect(photos.total).toBe(mapPhotoLimit);
    expect(photos.cursor).toBeUndefined();
    expect(photos.mapCapped).toBe(false);
    expect(JSON.parse(fetcher.mock.calls.at(-1)![1].body as string)).toMatchObject({
      cursor: String(mapPhotoLimit),
      page_size: 1000,
    });
    expect(fetcher).toHaveBeenCalledTimes(22);
    photos.dispose();
  },
);

it("retains a partly consumed Map page when refilling the ceiling", async () => {
  const photos = new Photos("scoped", vi.fn(), false, photoQuery, { projection: "map" });
  photos.items = Array.from({ length: mapPhotoLimit - 1 }, (_, index) => mapPhoto(index + 1));
  photos.started = true;
  photos.total = mapPhotoLimit + 1;
  photos.cursor = "remaining";
  const fetcher = vi.fn(async () =>
    Response.json({
      items: [],
      map_items: [mapPhoto(mapPhotoLimit), mapPhoto(mapPhotoLimit + 1)],
      total: mapPhotoLimit + 1,
    }),
  );
  stubPhotoFetch(fetcher);
  await photos.resume();
  expect(photos.items).toHaveLength(mapPhotoLimit);
  expect(photos.cursor).toBe("remaining");
  expect(photos.mapCapped).toBe(true);
  photos.items = photos.items.slice(1);
  photos.total--;
  await photos.resume();
  expect(photos.items).toHaveLength(mapPhotoLimit);
  expect(photos.items.at(-1)?.asset_id).toBe(`photo-${mapPhotoLimit + 1}`);
  expect(photos.cursor).toBeUndefined();
  expect(photos.mapCapped).toBe(false);
  expect(fetcher).toHaveBeenCalledTimes(2);
  photos.dispose();
});

it.each(["refresh", "expiry"])(
  "stops Map replacement at the located photo limit, %s",
  async (mode) => {
    const fetcher = vi.fn(async (_url: string, init: RequestInit) => {
      const request = JSON.parse(init.body as string);
      if (request.cursor === "expired")
        return Response.json({ code: "cursor_expired" }, { status: 410 });
      const start = Number(request.cursor ?? 0);
      return Response.json({
        items: [],
        map_items: Array.from({ length: 1000 }, (_, index) => mapPhoto(start + index + 2)),
        total: mapPhotoLimit + 1000,
        next_cursor: String(start + 1000),
      });
    });
    stubPhotoFetch(fetcher);
    const photos = new Photos("scoped", vi.fn(), false, photoQuery, { projection: "map" });
    photos.items = [mapPhoto(1)];
    photos.started = true;
    photos.total = 1;
    if (mode === "expiry") {
      photos.cursor = "expired";
      await photos.loadMore();
      await photos.retry();
    } else await photos.refresh();
    expect(photos.items).toHaveLength(mapPhotoLimit);
    expect(photos.items[0].asset_id).toBe("photo-2");
    expect(photos.items.at(-1)?.asset_id).toBe(`photo-${mapPhotoLimit + 1}`);
    expect(photos.total).toBe(mapPhotoLimit + 1000);
    expect(photos.cursor).toBe(String(mapPhotoLimit));
    expect(photos.mapCapped).toBe(true);
    expect(photos.error).toBe("");
    await photos.loadMore();
    await photos.resume();
    expect(fetcher).toHaveBeenCalledTimes(mode === "refresh" ? 20 : 21);
    photos.dispose();
  },
);

it.each([undefined, "map"] as const)(
  "revalidates absent selection with the %s selection scope",
  async (projection) => {
    const query = { ...photoQuery, text: "Canon", filters: { set_ids: ["album"] } };
    const fetcher = vi
      .fn()
      .mockResolvedValueOnce(response(projection ? [mapPhoto(1)] : [photo(1)]))
      .mockResolvedValueOnce(response(projection ? [] : [photo(2)], undefined, !!projection));
    stubPhotoFetch(fetcher);
    const photos = new Photos("scoped", vi.fn(), false, query, { projection });
    photos.items = projection ? [mapPhoto(1)] : [photo(1)];
    photos.started = true;
    photos.trashTargets = [photo(2)];
    photos.selectLoaded(["photo-2"]);
    await photos.refresh();
    expect(JSON.parse(fetcher.mock.calls[1][1].body).query).toEqual({
      ...(projection ? query : photoQuery),
      filters: { ...(projection ? query.filters : photoQuery.filters), asset_ids: ["photo-2"] },
    });
    expect([...photos.selection.selectedIDs]).toEqual(projection ? [] : ["photo-2"]);
    photos.dispose();
  },
);

it("retains prepared Map targets when a metadata edit leaves the inherited filter", async () => {
  const gps_bounds = { south: "-90", west: "-180", north: "90", east: "180" };
  const query = { ...photoQuery, text: "Trip", filters: { rating_min: 4, gps_bounds } };
  const before = preparedPhoto(1);
  before.values.rating = 5;
  const after = {
    ...before,
    revision: 2,
    node_revision: 2,
    values: { ...before.values, rating: 1 },
  };
  let rating = before.values.rating;
  const fetcher = vi.fn(async (url: string, init: RequestInit) => {
    if (url.endsWith("/photos/authored/edit")) {
      rating = after.values.rating;
      return Response.json({ receipt_id: "rated", before: [before], after: [after] });
    }
    const request = JSON.parse(init.body as string);
    return response(
      request.query.filters?.rating_min > rating ? [] : [mapPhoto(1)],
      undefined,
      true,
    );
  });
  stubPhotoFetch(fetcher);
  const photos = new Photos("scoped", vi.fn(), false, query, { projection: "map" });
  photos.items = [mapPhoto(1)];
  photos.started = true;
  photos.selectLoaded();
  photos.authored.targets = [before];
  await photos.authored.edit(photos.scope(), { rating: 1 }, false, async () => {
    await photos.refresh();
  });
  expect(photos.authored.error).toBe("");
  expect(photos.items).toEqual([]);
  expect(photos.authored.targets).toEqual([after]);
  expect([...photos.selectedIDs]).toEqual(["photo-1"]);
  const revalidation = JSON.parse(fetcher.mock.calls[2]![1].body as string);
  expect(revalidation.query).toEqual({
    ...photoQuery,
    filters: { gps_bounds, asset_ids: ["photo-1"] },
  });
  expect(revalidation).toMatchObject({ projection: "map", hidden: false });
  photos.dispose();
});

it("retries the same ranked continuation after pending loads are cancelled", async () => {
  const fetcher = vi
    .fn()
    .mockImplementationOnce(
      (_url: string, init: RequestInit) =>
        new Promise<Response>((_resolve, reject) => {
          init.signal!.addEventListener("abort", () => reject(init.signal!.reason), { once: true });
        }),
    )
    .mockResolvedValue(Response.json({ items: [photo(2)], total: 2, snapshot_id: "ranked" }));
  stubPhotoFetch(fetcher);
  const photos = new Photos("scoped", vi.fn(), false, {
    ...photoQuery,
    mode: "semantic",
    text: "sunset",
  });
  photos.items = [photo(1)];
  photos.started = true;
  photos.snapshotID = "ranked";
  photos.cursor = "ranked-next";
  const pending = photos.loadMore();
  await vi.waitFor(() => expect(fetcher).toHaveBeenCalledOnce());
  photos.cancelPending();
  await pending;
  await photos.retry();
  expect(JSON.parse(String(fetcher.mock.calls[1]![1].body))).toMatchObject({
    snapshot_id: "ranked",
    cursor: "ranked-next",
  });
  expect(photos.items.map((row) => row.asset_id)).toEqual(["photo-1", "photo-2"]);
  photos.dispose();
});

it("cancels the previous scope and carries album sort through paging and refresh", async () => {
  let finish!: (response: Response) => void;
  const fetcher = vi
    .fn()
    .mockImplementationOnce(() => new Promise((resolve) => (finish = resolve)))
    .mockResolvedValueOnce(response([photo(2)], "album-next"))
    .mockResolvedValueOnce(response([photo(3)]))
    .mockResolvedValueOnce(response([photo(2), photo(3)]));
  stubPhotoFetch(fetcher);
  const album = {
    ...photoQuery,
    filters: { set_ids: ["album"] },
    sort: { field: "added_time" as const, direction: "desc" as const },
  };
  const photos = new Photos("scoped", vi.fn(), false, album);
  photos.items = [photo(1)];
  photos.started = true;
  photos.cursor = "old-next";
  photos.scrollTop = 1200;
  photos.selectLoaded();
  photos.allResults = true;
  expect([...photos.selection.selectedIDs]).toEqual(["photo-1"]);
  const pending = photos.loadMore();
  const query = { ...album, sort: { field: "import_time" as const, direction: "desc" as const } };
  await photos.setSort(query.sort);
  finish(response([photo(4)]));
  await pending;
  expect(photos.items.map((item) => item.asset_id)).toEqual(["photo-2"]);
  expect(photos.selection.selectedIDs.size).toBe(0);
  expect(photos.allResults).toBe(false);
  expect(photos.scrollTop).toBe(0);
  await photos.loadMore();
  await photos.refresh();
  expect(fetcher.mock.calls.slice(1).map(([, init]) => JSON.parse(init.body).query)).toEqual([
    query,
    query,
    query,
  ]);
  expect(fetcher.mock.calls[0][1].signal.aborted).toBe(true);
  photos.dispose();
});

it.each(["confirmed", "stack member", "partial", "lost response", "rejected"])(
  "retains trash progress and reports completion: %s",
  async (kind) => {
    const partial = kind === "partial",
      lost = kind === "lost response",
      rejected = kind === "rejected",
      stacked = kind === "stack member";
    const fetcher = lost
      ? vi.fn().mockRejectedValueOnce(new TypeError("Failed to fetch"))
      : vi
          .fn()
          .mockResolvedValueOnce(
            rejected
              ? new Response(JSON.stringify({ detail: "Photo changed" }), { status: 412 })
              : new Response(JSON.stringify({ id: "photo-1", revision: 2 })),
          );
    if (partial || rejected)
      fetcher.mockResolvedValueOnce(
        new Response(JSON.stringify({ detail: "Photo changed" }), { status: 412 }),
      );
    fetcher.mockResolvedValueOnce(
      lost
        ? response([photo(1), photo(2)])
        : new Response(JSON.stringify({ detail: "Refresh unavailable" }), { status: 503 }),
    );
    stubPhotoFetch(fetcher);
    const photos = new Photos("scoped", vi.fn());
    photos.items = [photo(1), photo(2)];
    const otherStack = { asset_ids: ["photo-3", "photo-4"], representative_id: "photo-3" };
    if (stacked) {
      const stack = { asset_ids: ["photo-1", "photo-2"], representative_id: "photo-1" };
      photos.items = [
        ...[photo(1), photo(2)].map((row) => ({ ...row, stack })),
        ...[photo(3), photo(4)].map((row) => ({ ...row, stack: otherStack })),
      ];
    }
    photos.total = 7;
    photos.started = true;
    if (stacked) photos.selection = { selectedIDs: new Set(["photo-1"]), anchorID: "photo-1" };
    else if (partial || rejected) photos.selectLoaded();
    else photos.select("photo-1", new MouseEvent("click"), ["photo-1", "photo-2"]);
    const ontrashed = vi.fn();
    expect(await photos.trashSelected(undefined, ontrashed)).toBe(!partial && !lost && !rejected);
    expect(ontrashed).toHaveBeenCalledTimes(rejected ? 0 : 1);
    expect(photos.items.map((item) => item.asset_id)).toEqual(
      stacked
        ? ["photo-2", "photo-3", "photo-4"]
        : lost || rejected
          ? ["photo-1", "photo-2"]
          : ["photo-2"],
    );
    if (stacked) {
      expect(photos.items[0]).toMatchObject({ asset_id: "photo-2", stack: undefined });
      expect(photos.items.slice(1)).toEqual([
        { ...photo(3), stack: otherStack },
        { ...photo(4), stack: otherStack },
      ]);
    }
    expect(photos.total).toBe(lost ? 3 : rejected ? 7 : 6);
    expect([...photos.selection.selectedIDs]).toEqual(
      rejected ? ["photo-1", "photo-2"] : lost ? ["photo-1"] : partial ? ["photo-2"] : [],
    );
    expect(photos.trashTargets.map((item) => item.asset_id)).toEqual(
      rejected ? ["photo-1", "photo-2"] : lost ? ["photo-1"] : partial ? ["photo-2"] : [],
    );
    expect(photos.error).toBe(lost ? "" : "Refresh unavailable");
    photos.dispose();
  },
);

const rejectsPreview = (id = "photo-1", unchanged = 0) => ({
  targets: [{ asset_id: id, revision: 1, member_revision: 1 }],
  photos: 1,
  files: 1,
  unchanged,
  mixed: [],
  mixed_count: 0,
  selection_limit: 64,
});

it("ignores a closed rejects preview after reopening with a different selection", async () => {
  const preview = rejectsPreview("photo-2");
  let finishOld!: (response: Response) => void;
  let finishNew!: (response: Response) => void;
  const fetcher = vi
    .fn()
    .mockImplementationOnce(() => new Promise((resolve) => (finishOld = resolve)))
    .mockImplementationOnce(() => new Promise((resolve) => (finishNew = resolve)));
  vi.stubGlobal("fetch", fetcher);
  const photos = new Photos("scoped", vi.fn());
  photos.rejectsSelectionLimit = preview.selection_limit;
  photos.selection.selectedIDs = new Set(["photo-1"]);
  const old = photos.previewRejects(true);
  const signal = fetcher.mock.lastCall![1].signal as AbortSignal;
  photos.cancelRejects();
  expect(signal.aborted).toBe(true);
  photos.selection.selectedIDs = new Set(["photo-2"]);
  const current = photos.previewRejects(true);
  finishOld(
    Response.json({
      ...preview,
      targets: [{ asset_id: "photo-1", revision: 1, member_revision: 1 }],
    }),
  );
  await old;
  expect(photos.rejects).toBeUndefined();
  expect(photos.rejectsLoading).toBe(true);
  finishNew(Response.json(preview));
  await current;
  expect(photos.rejects).toEqual(preview);
  expect(photos.rejectsLoading).toBe(false);
  photos.dispose();
});

it.each(["Library", "selected", "over limit", "empty selection", "prepared"])(
  "bounds rejects requests while keeping Library available, scope=%s",
  async (scope) => {
    const preview = { ...rejectsPreview("photo-1", 4), selection_limit: 3 };
    const fetcher = vi.fn().mockImplementation(async () => Response.json(preview));
    vi.stubGlobal("fetch", fetcher);
    const photos = new Photos("scoped", vi.fn());
    await photos.previewRejects();
    expect(photos.rejectsSelectionLimit).toBe(3);
    fetcher.mockClear();
    photos.selection.selectedIDs = new Set(Array.from({ length: 4 }, (_, i) => `photo-${i}`));
    if (scope === "selected") photos.selection.selectedIDs = new Set(["photo-2", "photo-1"]);
    if (scope === "empty selection") photos.clearSelection();
    if (scope === "prepared") {
      photos.items = [photo(1)];
      photos.started = true;
      photos.selectAllResults();
      photos.authored.targets = [preparedPhoto(1), preparedPhoto(2)];
      photos.query = { ...photoQuery, filters: { flags: ["pick"] } };
      photos.items = [];
    }
    await photos.previewRejects(scope !== "Library");
    if (scope === "over limit" || scope === "empty selection") {
      expect(photos.rejectsError).toContain("3 photos");
      expect(fetcher).not.toHaveBeenCalled();
    } else {
      const selected = scope === "selected" || scope === "prepared";
      expect(photos.rejectsSelected).toBe(selected);
      const request = fetcher.mock.calls.find(([url]) => url.endsWith("/rejects/preflight"));
      expect(request).toBeDefined();
      const filters = JSON.parse(String(request![1].body)).query.filters;
      if (selected) expect(filters).toEqual({ asset_ids: ["photo-1", "photo-2"] });
      else expect(filters?.asset_ids).toBeUndefined();
      expect(photos.rejects).toEqual(preview);
    }
    photos.dispose();
  },
);

it.each(["confirmed", "server", "unknown ID", "missing ID", "maintenance busy", "audit refusal"])(
  "reconciles a rejects move after %s",
  async (outcome) => {
    const preview = rejectsPreview();
    const auditDetail = 'photo photo-1, file "reject.jpg": audit mutation unsupported';
    const refused = outcome === "maintenance busy" || outcome === "audit refusal";
    const fetcher = vi.fn().mockResolvedValueOnce(Response.json(preview));
    if (outcome === "confirmed")
      fetcher.mockResolvedValueOnce(Response.json({ moved: ["photo-1"] }));
    else if (outcome === "unknown ID")
      fetcher.mockResolvedValueOnce(Response.json({ moved: ["photo-2"] }));
    else if (outcome === "missing ID") fetcher.mockResolvedValueOnce(Response.json({ moved: [] }));
    else if (outcome === "server")
      fetcher.mockResolvedValueOnce(
        Response.json({ detail: "Internal error", code: "internal" }, { status: 500 }),
      );
    else if (outcome === "maintenance busy")
      fetcher.mockResolvedValueOnce(
        Response.json({ detail: "Move refused", code: "maintenance_busy" }, { status: 503 }),
      );
    else
      fetcher.mockResolvedValueOnce(
        Response.json({ detail: auditDetail, code: "audit_mutation_unsupported" }, { status: 409 }),
      );
    fetcher.mockResolvedValueOnce(
      Response.json({ detail: "Refresh unavailable" }, { status: 503 }),
    );
    vi.stubGlobal("fetch", fetcher);
    const photos = new Photos("scoped", vi.fn());
    photos.items = [photo(1), photo(2)];
    photos.total = 7;
    photos.started = true;
    photos.selectLoaded();
    await photos.previewRejects(false);
    const changed = vi.fn();
    const restore = vi.fn(async () => {});
    const preserve = vi.fn(() => restore);
    expect(await photos.trashRejects(preserve, changed)).toBe(outcome === "confirmed");
    expect(JSON.parse(fetcher.mock.calls[1][1].body)).toEqual({
      hidden: false,
      targets: preview.targets,
    });
    expect(changed).toHaveBeenCalledTimes(refused ? 0 : 1);
    expect(photos.rejectsError).toBe(
      outcome === "confirmed"
        ? ""
        : outcome === "maintenance busy"
          ? "Move refused"
          : outcome === "audit refusal"
            ? `${auditDetail} The batch stayed in Docbank. Close this dialog, select up to 64 other photos, and choose Selected photos.`
            : "The move may have completed. Refresh Photos before trying again.",
    );
    expect(photos.rejects).toBeUndefined();
    expect(photos.error).toBe("Refresh unavailable");
    if (outcome === "confirmed") {
      expect(photos.items).toEqual([photo(2)]);
      expect([...photos.selection.selectedIDs]).toEqual(["photo-2"]);
      expect(preserve).toHaveBeenCalledOnce();
      expect(restore).toHaveBeenCalledOnce();
    } else if (refused) {
      expect([...photos.selection.selectedIDs]).toEqual(["photo-1", "photo-2"]);
    }
    photos.dispose();
  },
);

it("conceals after a confirmed hide while finishing the captured batch and reporting failures", async () => {
  let finish!: (response: Response) => void;
  const fetcher = vi
    .fn()
    .mockResolvedValueOnce(Response.json({ id: "photo-1", revision: 2 }))
    .mockImplementationOnce(() => new Promise<Response>((resolve) => (finish = resolve)));
  stubPhotoFetch(fetcher);
  const photos = new Photos("scoped", vi.fn());
  photos.items = [photo(1), photo(2)];
  photos.started = true;
  photos.selectLoaded();
  const report = vi.fn();
  const completed = vi.fn();
  const conceal = vi.fn(async () => photos.dispose());
  const write = photos.setHidden("photo-1", undefined, completed, report, conceal);
  await vi.waitFor(() => expect(finish).toBeDefined());
  expect(conceal).toHaveBeenCalledOnce();
  expect(completed).not.toHaveBeenCalled();
  finish(Response.json({ detail: "Stale revision" }, { status: 412 }));
  await write;
  expect(completed).toHaveBeenCalledOnce();
  expect(report).toHaveBeenLastCalledWith("1 photo failed: Stale revision");
});

it.each([
  { kind: "hide", refused: false },
  { kind: "trash", refused: false },
  { kind: "trash", refused: true },
])(
  "reconciles uncertain $kind outcomes and keeps refused targets, refused=$refused",
  async ({ kind, refused }) => {
    const fetcher = vi.fn();
    if (refused)
      fetcher
        .mockResolvedValueOnce(Response.json({ detail: "Stale revision" }, { status: 412 }))
        .mockResolvedValueOnce(response([photo(1)]));
    else
      fetcher
        .mockRejectedValueOnce(new TypeError("Reply lost after commit"))
        .mockRejectedValueOnce(new Error("Refresh unavailable"));
    stubPhotoFetch(fetcher);
    const photos = new Photos("scoped", vi.fn());
    photos.items = [photo(1)];
    photos.started = true;
    photos.selectLoaded();
    const changed = vi.fn();
    if (kind === "trash") expect(await photos.trashSelected(undefined, changed)).toBe(false);
    else await photos.setHidden("photo-1", undefined, changed);
    expect(changed).toHaveBeenCalledTimes(refused ? 0 : 1);
    expect(photos.items).toEqual([photo(1)]);
    expect(photos.trashTargets).toEqual([photo(1)]);
    expect([...photos.selection.selectedIDs]).toEqual(["photo-1"]);
    expect(fetcher).toHaveBeenCalledTimes(2);
    photos.dispose();
  },
);

it.each([
  ["hidden_not_configured", 409, "Hidden has no passcode. Choose Hide again to set one."],
  ["hidden_locked", 403, "This photo is already hidden."],
])("explains a rejected hide with %s", async (code, status, message) => {
  const fetcher = vi
    .fn()
    .mockResolvedValueOnce(
      Response.json({ code, detail: "Server failure" }, { status: Number(status) }),
    )
    .mockResolvedValueOnce(response([photo(1)]));
  stubPhotoFetch(fetcher);
  const authFailure = vi.fn();
  const photos = new Photos("scoped", authFailure);
  photos.items = [photo(1)];
  photos.started = true;
  await photos.setHidden("photo-1");
  expect(photos.actionError).toBe(`1 photo failed: ${message}`);
  expect(authFailure).not.toHaveBeenCalled();
  photos.dispose();
});

it.each(["loaded", "prepared"])("binds retries to captured revisions: %s", async (mode) => {
  const revision = mode === "loaded" ? 1 : 7;
  const fetcher = vi
    .fn()
    .mockResolvedValueOnce(new Response(JSON.stringify({ id: "photo-1", revision: revision + 1 })))
    .mockResolvedValueOnce(
      new Response(JSON.stringify({ detail: "Photo changed" }), { status: 412 }),
    )
    .mockResolvedValueOnce(response([photo(3)]))
    .mockResolvedValueOnce(response([photo(2)]))
    .mockResolvedValueOnce(new Response(JSON.stringify({ id: "photo-2", revision: revision + 1 })))
    .mockResolvedValueOnce(response([photo(3)]));
  stubPhotoFetch(fetcher);
  const photos = new Photos("scoped", vi.fn());
  photos.items = [photo(1), photo(2)];
  photos.started = true;
  photos.selectLoaded();
  if (mode !== "loaded") {
    photos.authored.targets = [1, 2].map((id) =>
      preparedPhoto(id, { asset_revision: revision, revision: 2 }),
    );
    photos.items = [];
  }
  const invalidateDocuments = vi.fn();
  expect(await photos.trashSelected(undefined, invalidateDocuments)).toBe(false);
  expect(invalidateDocuments).toHaveBeenCalledTimes(1);
  expect(fetcher.mock.calls[0][0]).toBe("/api/v1/photos/assets/photo-1/trash");
  expect(new Headers(fetcher.mock.calls[0][1].headers).get("If-Match")).toBe(String(revision));
  expect([...photos.selection.selectedIDs]).toEqual(["photo-2"]);
  expect(photos.trashError).toBe("Photo changed");
  expect(photos.items.map((item) => item.asset_id)).toEqual(["photo-3"]);
  expect(photos.trashTargets.map((item) => item.asset_id)).toEqual(["photo-2"]);
  expect(await photos.trashSelected(undefined, invalidateDocuments)).toBe(true);
  expect(fetcher.mock.calls[4][0]).toBe("/api/v1/photos/assets/photo-2/trash");
  expect(new Headers(fetcher.mock.calls[4][1].headers).get("If-Match")).toBe(String(revision));
  expect(photos.trashTargets).toEqual([]);
  expect(invalidateDocuments).toHaveBeenCalledTimes(2);
  photos.selection.selectedIDs.add("unloaded");
  expect(await photos.trashSelected()).toBe(false);
  photos.dispose();
});

it("binds retries to displayed revisions", async () => {
  const updated = { ...photo(1), revision: 2 };
  const loadedFetcher = vi
    .fn()
    .mockResolvedValueOnce(
      new Response(JSON.stringify({ detail: "Photo changed" }), { status: 412 }),
    )
    .mockResolvedValueOnce(response([updated]))
    .mockResolvedValueOnce(
      new Response(JSON.stringify({ detail: "Photo changed again" }), { status: 412 }),
    )
    .mockResolvedValueOnce(response([{ ...updated, revision: 3 }]));
  stubPhotoFetch(loadedFetcher);
  const loaded = new Photos("scoped", vi.fn());
  loaded.items = [photo(1)];
  loaded.started = true;
  loaded.selectLoaded();
  expect(await loaded.trashSelected()).toBe(false);
  expect(await loaded.trashSelected()).toBe(false);
  expect(loadedFetcher.mock.calls[2][0]).toBe("/api/v1/photos/assets/photo-1/trash");
  expect(new Headers(loadedFetcher.mock.calls[2][1].headers).get("If-Match")).toBe("2");
  expect(loaded.selection.selectedIDs.has("photo-1")).toBe(true);
  loaded.dispose();
});

it.each(["replace", "checkbox", "loaded", "add"])(
  "uses current selection after a failure: %s",
  async (mode) => {
    const fetcher = vi
      .fn()
      .mockResolvedValueOnce(
        new Response(JSON.stringify({ detail: "Photo changed" }), { status: 412 }),
      )
      .mockResolvedValueOnce(response(mode === "checkbox" ? [photo(1), photo(2)] : [photo(2)]));
    if (mode !== "checkbox") fetcher.mockResolvedValueOnce(response([photo(1)]));
    stubPhotoFetch(fetcher);
    const photos = new Photos("scoped", vi.fn());
    photos.items = [photo(1), photo(2)];
    photos.started = true;
    photos.select("photo-1", new MouseEvent("click"), ["photo-1", "photo-2"]);
    expect(await photos.trashSelected()).toBe(false);
    if (mode === "replace") photos.select("photo-2", new MouseEvent("click"), ["photo-2"]);
    if (mode === "checkbox") {
      photos.check("photo-1", false, false, ["photo-1", "photo-2"]);
      photos.check("photo-2", true, false, ["photo-1", "photo-2"]);
    }
    if (mode === "loaded") photos.selectLoaded();
    if (mode === "add") photos.check("photo-2", true, false, ["photo-2"]);
    const expected = mode === "add" ? ["photo-1", "photo-2"] : ["photo-2"];
    for (const id of expected)
      fetcher.mockResolvedValueOnce(new Response(JSON.stringify({ id, revision: 2 })));
    fetcher.mockResolvedValueOnce(response([]));
    expect(await photos.trashSelected()).toBe(true);
    expect(
      fetcher.mock.calls
        .filter(([url]) => url.endsWith("/trash"))
        .slice(1)
        .map((call) => call[0]),
    ).toEqual(expected.map((id) => `/api/v1/photos/assets/${id}/trash`));
    expect(photos.trashTargets).toEqual([]);
    photos.dispose();
  },
);

it("retains timeline counts during refresh and rejects a stale reply", async () => {
  const first = photoTimelineCounts([["2024-02-29", 8996]], { missing: 4 });
  const second = photoTimelineCounts([["2024-01-01", 20]]);
  let finish!: (page: snapshots.PhotoTimelineCounts) => void;
  let replace!: (page: snapshots.PhotoTimelineCounts) => void;
  const create = vi
    .spyOn(snapshots, "fetchPhotoTimeline")
    .mockResolvedValueOnce(first)
    .mockImplementationOnce(() => new Promise((resolve) => (finish = resolve)))
    .mockImplementationOnce(() => new Promise((resolve) => (replace = resolve)));
  vi.stubGlobal("fetch", vi.fn().mockResolvedValue(response([photo(1)])));
  const photos = new Photos("scoped", vi.fn());
  await photos.loadTimeline();
  const pending = photos.loadTimeline();
  const oldSignal = create.mock.calls[1][2];
  await photos.refresh();
  expect(photos.timeline?.total).toBe(9000);
  expect(photos.timelineLoading).toBe(true);
  finish(photoTimelineCounts([["2024-02-29", 100]]));
  await pending;
  expect(oldSignal.aborted).toBe(true);
  expect(photos.timeline?.total).toBe(9000);
  replace(second);
  await vi.waitFor(() => expect(photos.timeline?.total).toBe(20));
  expect(create.mock.calls[2][1].sort.field).toBe("capture_time");
  expect(create.mock.calls[2][1].filters).toEqual({});
  photos.dispose();
});

it("reports an unauthorized timeline request to the failure callback", async () => {
  vi.spyOn(snapshots, "fetchPhotoTimeline").mockRejectedValue(
    new APIError("Expired", 401, "unauthorized"),
  );
  const failure = vi.fn();
  const photos = new Photos("scoped", failure);
  await photos.loadTimeline();
  expect(photos.timeline).toBeUndefined();
  expect(photos.timelineError).toBe("");
  expect(failure).toHaveBeenCalledOnce();
  photos.dispose();
});

it("resumes an interrupted timeline request", async () => {
  const receipt = photoTimelineCounts([["2024-02-29", 7]]);
  const create = vi
    .spyOn(snapshots, "fetchPhotoTimeline")
    .mockImplementationOnce(() => new Promise(() => {}))
    .mockResolvedValueOnce(receipt);
  const photos = new Photos("scoped", vi.fn());
  void photos.loadTimeline();
  expect(photos.timelineLoading).toBe(true);
  photos.cancelPending();
  photos.started = true;
  await photos.resume();
  expect(create).toHaveBeenCalledTimes(2);
  await waitFor(() => expect(photos.timeline).toEqual(receipt.facets[0]));
  photos.dispose();
});

it.each([
  [
    "snapshot_too_large",
    new APIError("Too many photos", 413, "snapshot_too_large"),
    "Timeline exceeds its limits.",
  ],
  [
    "member_budget_exceeded",
    photoTimelineCounts([], { available: false, reason: "member_budget_exceeded" }),
    "Too many photos for timeline counts.",
  ],
  [
    "snapshot_busy",
    new APIError("Busy", 503, "snapshot_busy"),
    "Timeline is busy. Retry in a moment.",
  ],
  [
    "an unavailable answer",
    photoTimelineCounts([], { available: false, reason: "time_budget_exceeded" }),
    "Timeline took too long. Try again.",
  ],
])("keeps the last counts after %s and says why", async (_name, outcome, message) => {
  const counts = vi
    .spyOn(snapshots, "fetchPhotoTimeline")
    .mockResolvedValueOnce(photoTimelineCounts([["2024-02-29", 3]]));
  if (outcome instanceof Error) counts.mockRejectedValueOnce(outcome);
  else counts.mockResolvedValueOnce(outcome);
  const photos = new Photos("scoped", vi.fn());
  await photos.loadTimeline();
  await photos.loadTimeline();
  expect(photos.timeline?.total).toBe(3);
  expect(photos.timelineError).toBe(message);
  photos.dispose();
});

it("keeps earlier pages on failure, waits for Retry, and reuses the failed cursor", async () => {
  const fetcher = vi.fn();
  stubPhotoFetch(fetcher);
  const photos = new Photos("scoped", vi.fn());
  let finish!: (response: Response) => void;
  let release!: () => void;
  fetcher
    .mockImplementationOnce(() => new Promise((resolve) => (finish = resolve)))
    .mockResolvedValueOnce(
      new Response(JSON.stringify({ detail: "Temporary read failure" }), { status: 503 }),
    )
    .mockResolvedValueOnce(response([photo(2), photo(3)]));
  const restore = vi.fn(() => new Promise<void>((resolve) => (release = resolve)));
  const preserve = vi.fn(() => restore);
  const initial = photos.loadMore(preserve);
  expect(preserve).not.toHaveBeenCalled();
  finish(response([photo(1)], "next-page"));
  await vi.waitFor(() => expect(restore).toHaveBeenCalledTimes(1));
  await photos.loadMore();
  expect(fetcher).toHaveBeenCalledTimes(1);
  expect(photos.loading).toBe(true);
  release();
  await initial;
  restore.mockImplementation(async () => {});
  await photos.loadMore(preserve);
  expect(photos.items.map((item) => item.asset_id)).toEqual(["photo-1"]);
  expect(photos.error).toBe("Temporary read failure");
  await photos.loadMore();
  expect(fetcher).toHaveBeenCalledTimes(2);
  await photos.retry(preserve);
  expect(preserve).toHaveBeenCalledTimes(2);
  expect(restore).toHaveBeenCalledTimes(2);
  expect(photos.items).toHaveLength(3);
  expect(JSON.parse(fetcher.mock.calls[2][1].body).cursor).toBe("next-page");
  expect(fetcher.mock.calls[0][1].headers.get("X-Docbank-Web-Session")).toBe("scoped");
  await photos.loadMore();
  expect(fetcher).toHaveBeenCalledTimes(3);
  photos.dispose();
});

it("stages multiple replacement pages and preserves accepted rows on a failed refresh", async () => {
  const fetcher = vi
    .fn()
    .mockResolvedValueOnce(response([photo(1), photo(2)], "next"))
    .mockResolvedValueOnce(response([photo(3)], "old-tail"))
    .mockResolvedValueOnce(response([photo(4), photo(1)], "replacement"))
    .mockResolvedValueOnce(new Response("{}", { status: 503 }))
    .mockResolvedValueOnce(response([photo(4), photo(1)], "replacement"))
    .mockResolvedValueOnce(response([photo(2), photo(3)], "new-tail"));
  stubPhotoFetch(fetcher);
  const restore = vi.fn(async () => {});
  const preserve = vi.fn(() => restore);
  const photos = new Photos("scoped", vi.fn());
  await photos.loadMore();
  await photos.loadMore();
  photos.select("photo-2", new MouseEvent("click"), ["photo-1", "photo-2", "photo-3"]);
  await photos.refresh(preserve);
  expect(preserve).not.toHaveBeenCalled();
  expect(photos.items.map((item) => item.asset_id)).toEqual(["photo-1", "photo-2", "photo-3"]);
  expect(photos.cursor).toBe("old-tail");
  expect([...photos.selection.selectedIDs]).toEqual(["photo-2"]);
  expect(restore).not.toHaveBeenCalled();
  photos.cancelPending();
  await photos.resume(preserve);
  expect(fetcher).toHaveBeenCalledTimes(4);
  await photos.retry(preserve);
  expect(preserve).toHaveBeenCalledTimes(1);
  expect(photos.items.map((item) => item.asset_id)).toEqual([
    "photo-4",
    "photo-1",
    "photo-2",
    "photo-3",
  ]);
  expect(photos.cursor).toBe("new-tail");
  expect(restore).toHaveBeenCalledTimes(1);
  fetcher
    .mockResolvedValueOnce(
      new Response(JSON.stringify({ code: "cursor_expired" }), { status: 422 }),
    )
    .mockResolvedValueOnce(response([photo(4), photo(1), photo(2), photo(3)], "renewed"))
    .mockResolvedValueOnce(response([photo(5)], "newer-tail"));
  await photos.loadMore();
  await photos.retry();
  expect(JSON.parse(fetcher.mock.calls[7][1].body).cursor).toBeUndefined();
  expect(photos.items.map((item) => item.asset_id)).toEqual([
    "photo-4",
    "photo-1",
    "photo-2",
    "photo-3",
    "photo-5",
  ]);
  expect([...photos.selection.selectedIDs]).toEqual(["photo-2"]);
  photos.selectLoaded();
  fetcher
    .mockResolvedValueOnce(response([photo(1)], "more"))
    .mockResolvedValueOnce(response([photo(6), photo(7), photo(8), photo(9)], "bounded"))
    .mockResolvedValueOnce(response([]));
  await photos.refresh();
  expect(photos.items.map((item) => item.asset_id)).toEqual([
    "photo-1",
    "photo-6",
    "photo-7",
    "photo-8",
    "photo-9",
  ]);
  expect([...photos.selection.selectedIDs]).toEqual(["photo-1"]);
  expect(photos.cursor).toBe("bounded");
  const boundedCalls = fetcher.mock.calls.length;
  fetcher
    .mockResolvedValueOnce(response([photo(9)], "shortcut"))
    .mockResolvedValueOnce(response([]));
  await photos.refresh();
  expect(fetcher).toHaveBeenCalledTimes(boundedCalls + 2);
  expect(photos.items.map((item) => item.asset_id)).toEqual(["photo-9"]);
  expect(photos.cursor).toBe("shortcut");
  let finishReplacement!: (response: Response) => void;
  fetcher
    .mockImplementationOnce(() => new Promise((resolve) => (finishReplacement = resolve)))
    .mockResolvedValueOnce(response([photo(10), photo(11)], "resumed-refresh"));
  const interruptedRefresh = photos.refresh();
  photos.cancelPending();
  expect(photos.loading).toBe(false);
  const refreshStart = fetcher.mock.calls.length;
  await photos.resume(preserve);
  expect(JSON.parse(fetcher.mock.calls[refreshStart][1].body).cursor).toBeUndefined();
  finishReplacement(response([photo(99)]));
  await interruptedRefresh;
  expect(photos.items.map((item) => item.asset_id)).toEqual(["photo-10", "photo-11"]);
  fetcher
    .mockResolvedValueOnce(
      new Response(JSON.stringify({ code: "cursor_expired" }), { status: 422 }),
    )
    .mockImplementationOnce(() => new Promise((resolve) => (finishReplacement = resolve)))
    .mockResolvedValueOnce(response([photo(10), photo(11)], "resumed-expiry"))
    .mockResolvedValueOnce(response([photo(12)], "forward"));
  await photos.loadMore();
  const interruptedExpiry = photos.retry();
  photos.cancelPending();
  const expiryStart = fetcher.mock.calls.length;
  await photos.resume(preserve);
  expect(JSON.parse(fetcher.mock.calls[expiryStart][1].body).cursor).toBeUndefined();
  finishReplacement(response([photo(99)]));
  await interruptedExpiry;
  expect(photos.items.map((item) => item.asset_id)).toEqual(["photo-10", "photo-11", "photo-12"]);
  const completedCalls = fetcher.mock.calls.length;
  await photos.resume();
  expect(fetcher).toHaveBeenCalledTimes(completedCalls);
  const timer = new AbortController();
  vi.spyOn(AbortSignal, "timeout").mockReturnValue(timer.signal);
  fetcher.mockImplementationOnce(
    (_url, init: RequestInit) =>
      new Promise((_resolve, reject) =>
        init.signal!.addEventListener("abort", () => reject(init.signal!.reason)),
      ),
  );
  const refresh = photos.refresh();
  timer.abort(new DOMException("Timed out", "TimeoutError"));
  await refresh;
  expect(photos.error).toContain("timed out");
  photos.dispose();
});

it("copies page relevance availability on load and refresh", async () => {
  let relevanceAvailable = true;
  let nextID = 13;
  const capabilityFetch = vi.fn(async () =>
    Response.json({ items: [photo(nextID++)], total: 1, relevance_available: relevanceAvailable }),
  );
  stubPhotoFetch(capabilityFetch);
  const capabilityPhotos = new Photos("session", vi.fn());
  await capabilityPhotos.loadMore();
  expect(capabilityPhotos.relevanceAvailable).toBe(true);
  expect(await capabilityPhotos.refresh(), capabilityPhotos.error).toBe(true);
  expect(capabilityPhotos.items[0].asset_id).toBe("photo-14");
  relevanceAvailable = false;
  await capabilityPhotos.refresh();
  expect(capabilityPhotos.relevanceAvailable).toBe(false);
  expect(capabilityPhotos.items[0].asset_id).toBe("photo-15");
  capabilityPhotos.dispose();
});

it("restarts Library expiry recovery after its second page fails", async () => {
  const first = Array.from({ length: 250 }, (_, index) => photo(index + 1));
  const second = Array.from({ length: 250 }, (_, index) => photo(index + 251));
  const fetcher = vi
    .fn()
    .mockResolvedValueOnce(response(first, "expired"))
    .mockResolvedValueOnce(Response.json({ code: "cursor_expired" }, { status: 422 }))
    .mockResolvedValueOnce(response(first, "recovery-second"))
    .mockResolvedValueOnce(Response.json({ detail: "Page unavailable" }, { status: 503 }))
    .mockResolvedValueOnce(response(first, "recovery-second"))
    .mockResolvedValueOnce(response(second, "recovery-third"));
  stubPhotoFetch(fetcher);
  const photos = new Photos("scoped", vi.fn());
  await photos.loadMore();
  await photos.loadMore();
  await photos.retry();
  expect(photos.items).toEqual(first);
  expect(photos.error).toBe("Page unavailable");
  await photos.retry();
  expect(fetcher.mock.calls.map(([, init]) => JSON.parse(init.body).cursor)).toEqual([
    undefined,
    "expired",
    undefined,
    "recovery-second",
    undefined,
    "recovery-second",
  ]);
  expect(photos.items).toEqual([...first, ...second]);
  expect(photos.cursor).toBe("recovery-third");
  photos.dispose();
});

it.each(["unavailable", "cursor_expired", "invalid_photo_cursor"])(
  "retries a staged Map refresh after %s",
  async (failure) => {
    const rejected = failure !== "unavailable";
    const first = mapPhoto(1),
      second = mapPhoto(2);
    const fetcher = vi
      .fn()
      .mockResolvedValueOnce(response([first], "second"))
      .mockResolvedValueOnce(
        Response.json(
          { code: failure, detail: "Page unavailable" },
          { status: rejected ? 422 : 503 },
        ),
      );
    if (rejected) fetcher.mockResolvedValueOnce(response([first], "renewed-second"));
    fetcher.mockResolvedValueOnce(response([second]));
    stubPhotoFetch(fetcher);
    const photos = new Photos("scoped", vi.fn(), false, photoQuery, { projection: "map" });
    photos.items = [mapPhoto(3)];
    photos.started = true;
    expect(await photos.refresh()).toBe(false);
    expect(photos.items.map((row) => row.asset_id)).toEqual(["photo-3"]);
    await photos.retry();
    expect(fetcher.mock.calls.map(([, init]) => JSON.parse(init.body).cursor)).toEqual(
      rejected
        ? [undefined, "second", undefined, "renewed-second"]
        : [undefined, "second", "second"],
    );
    expect(photos.items).toEqual([first, second]);
    expect(photos.staged).toBeUndefined();
    photos.dispose();
  },
);

it("ignores canceled reads while a later request continues", async () => {
  let finish!: (value: Response) => void;
  let finishNew!: (value: Response) => void;
  const fetcher = vi
    .fn()
    .mockImplementationOnce(() => new Promise((resolve) => (finish = resolve)))
    .mockResolvedValueOnce(response([photo(2)], "next"));
  stubPhotoFetch(fetcher);
  const photos = new Photos("scoped", vi.fn());
  const initial = photos.resume();
  photos.cancelPending();
  await photos.resume();
  finish(response([photo(1)]));
  await initial;
  expect(photos.items.map((item) => item.asset_id)).toEqual(["photo-2"]);
  fetcher
    .mockImplementationOnce(() => new Promise((resolve) => (finish = resolve)))
    .mockImplementationOnce(() => new Promise((resolve) => (finishNew = resolve)));
  const old = photos.loadMore();
  photos.cancelPending();
  const current = photos.loadMore();
  finish(response([photo(3)]));
  await old;
  expect(photos.items.map((item) => item.asset_id)).toEqual(["photo-2"]);
  expect(photos.loading).toBe(true);
  finishNew(response([photo(4)]));
  await current;
  expect(photos.items.map((item) => item.asset_id)).toEqual(["photo-2", "photo-4"]);
  fetcher
    .mockImplementationOnce(() => new Promise((resolve) => (finish = resolve)))
    .mockImplementationOnce(() => new Promise((resolve) => (finishNew = resolve)));
  const replaced = photos.refresh();
  photos.cancelPending();
  const replacement = photos.refresh();
  finish(response([photo(99)]));
  await replaced;
  expect(photos.items.map((item) => item.asset_id)).toEqual(["photo-2", "photo-4"]);
  finishNew(response([photo(2)]));
  await replacement;
  expect(photos.items.map((item) => item.asset_id)).toEqual(["photo-2"]);
  fetcher
    .mockResolvedValueOnce(new Response("{}", { status: 503 }))
    .mockImplementationOnce(() => new Promise((resolve) => (finish = resolve)));
  await photos.refresh();
  const late = photos.retry();
  photos.dispose();
  finish(response([photo(3)]));
  await late;
  await photos.resume();
  expect(photos.items[0].asset_id).toBe("photo-2");
});

it("maps single, modifier and checkbox clicks to selection", () => {
  const photos = new Photos("scoped", vi.fn());
  const ids = ["photo-0", "photo-1", "photo-2"];
  photos.select(ids[0], new MouseEvent("click"), ids);
  photos.select(ids[2], new MouseEvent("click", { shiftKey: true }), ids);
  expect(photos.selection.selectedIDs.size).toBe(3);
  photos.select(ids[1], new MouseEvent("click", { metaKey: true }), ids);
  expect(photos.selection.selectedIDs.has(ids[1])).toBe(false);
  photos.select(ids[2], new MouseEvent("click", { ctrlKey: true }), ids);
  expect(photos.selection.selectedIDs.has(ids[2])).toBe(false);
  photos.check(ids[1], true, false, ids);
  expect(photos.selection.selectedIDs.has(ids[1])).toBe(true);
  photos.select(ids[0], new MouseEvent("click"), ids);
  expect([...photos.selection.selectedIDs]).toEqual([ids[0]]);
  photos.dispose();
});

it("remembers density with safe defaults for unknown or unavailable storage", async () => {
  const photos = new Photos("scoped", vi.fn());
  new Photos("scoped", vi.fn()).setDensity("large");
  expect(photos.density).toBe("large");
  photos.setDensity("compact");
  expect(new Photos("scoped", vi.fn()).density).toBe("compact");
  localStorage.setItem("docbank.photos.density", "__proto__");
  expect(loadDensity()).toBe("comfortable");
  vi.spyOn(Storage.prototype, "getItem").mockImplementation(() => {
    throw new Error("disabled");
  });
  vi.spyOn(Storage.prototype, "setItem").mockImplementation(() => {
    throw new Error("disabled");
  });
  expect(loadDensity()).toBe("comfortable");
  expect(() => photos.setDensity("large")).not.toThrow();
  expect(photos.density).toBe("large");
  photos.dispose();
});

it("times each replacement page separately", async () => {
  const timers: AbortController[] = [];
  vi.spyOn(AbortSignal, "timeout").mockImplementation(() => {
    const timer = new AbortController();
    timers.push(timer);
    return timer.signal;
  });
  const fetcher = vi
    .fn()
    .mockResolvedValueOnce(response([photo(1)], "second"))
    .mockResolvedValueOnce(response([photo(2)], "third"))
    .mockResolvedValueOnce(response([photo(1)], "refresh-second"))
    .mockImplementationOnce(async () => {
      timers[0].abort(new DOMException("Timed out", "TimeoutError"));
      return response([photo(2)], "third");
    });
  stubPhotoFetch(fetcher);
  const photos = new Photos("scoped", vi.fn());
  await photos.loadMore();
  await photos.loadMore();
  await photos.refresh();
  expect(timers).toHaveLength(2);
  expect(photos.error).toBe("");
  expect(photos.items.map((item) => item.asset_id)).toEqual(["photo-1", "photo-2"]);
  photos.dispose();
});

it("accepts a Map refresh when the completed listing timeout expires during eligibility lookup", async () => {
  const timer = new AbortController();
  vi.spyOn(AbortSignal, "timeout").mockReturnValueOnce(timer.signal);
  const photos = new Photos("scoped", vi.fn(), false, photoQuery, { projection: "map" });
  photos.items = [mapPhoto(1)];
  photos.started = true;
  photos.trashTargets = [photo(2)];
  photos.selectLoaded(["photo-2"]);
  const fetcher = vi
    .fn()
    .mockResolvedValueOnce(response([{ ...mapPhoto(1), revision: 2 }]))
    .mockImplementationOnce(async () => {
      timer.abort(new DOMException("Timed out", "TimeoutError"));
      return response([mapPhoto(2)]);
    });
  stubPhotoFetch(fetcher);
  expect(await photos.refresh()).toBe(true);
  expect(photos.items[0].revision).toBe(2);
  expect([...photos.selection.selectedIDs]).toEqual(["photo-2"]);
  expect(photos.error).toBe("");
  photos.dispose();
});

it.each(
  [false, true].flatMap((hidden) =>
    ["success", "failure", "cancel"].map((outcome) => ({ hidden, outcome })),
  ),
)(
  "revalidates off-prefix captured selections and conceals metadata until successful, hidden=$hidden outcome=$outcome",
  async ({ hidden, outcome }) => {
    const prefix = Array.from({ length: 250 }, (_, index) => photo(index + 1));
    const previous = prefix.map((item) => ({ ...item, name: `Earlier ${item.name}` }));
    const captured = Array.from({ length: 65 }, (_, index) => photo(index + 1001));
    const photos = new Photos("scoped", vi.fn(), hidden);
    photos.items = previous;
    photos.started = true;
    photos.trashTargets = captured;
    photos.selection = {
      selectedIDs: new Set(captured.map((item) => item.asset_id)),
      anchorID: captured[0].asset_id,
    };
    let groups = 0;
    let canceledState: { validating: boolean; concealed: boolean } | undefined;
    const fetcher = vi.fn(async (url: string, options: RequestInit) => {
      if (!url.endsWith("/query"))
        return Response.json({ detail: "Stale revision" }, { status: 412 });
      const body = JSON.parse(String(options.body));
      expect(body.hidden).toBe(hidden);
      const ids: string[] | undefined = body.query.filters?.asset_ids;
      if (!ids) return response(prefix, "more");
      expect(ids.length).toBeLessThanOrEqual(64);
      groups++;
      if (groups === 2 && outcome === "failure")
        return Response.json({ detail: "Eligibility unavailable" }, { status: 503 });
      if (groups === 2 && outcome === "cancel") {
        photos.cancelPending();
        canceledState = {
          validating: photos.authored.validating,
          concealed: photos.authored.concealed,
        };
      }
      return response(
        captured
          .filter((item) => ids.includes(item.asset_id) && item !== captured[64])
          .map((item) => ({ ...item, revision: 7 })),
      );
    });
    vi.stubGlobal("fetch", fetcher);
    const accepted = outcome === "success";
    expect(await photos.refresh()).toBe(accepted);
    if (outcome === "cancel") expect(canceledState).toEqual({ validating: false, concealed: true });
    expect(photos.authored.validating).toBe(false);
    expect(photos.authored.concealed).toBe(!accepted);
    expect(groups).toBe(2);
    expect(photos.items).toEqual(accepted ? prefix : previous);
    if (outcome === "success") {
      expect([...photos.selection.selectedIDs]).toEqual(
        captured.slice(0, 64).map((item) => item.asset_id),
      );
      expect(photos.trashTargets).toEqual(
        captured.slice(0, 64).map((item) => ({ ...item, revision: 7 })),
      );
      await photos.setHidden(captured[0].asset_id);
      const writes = fetcher.mock.calls.filter(([url]) => !url.endsWith("/query"));
      expect(writes).toHaveLength(64);
      expect(writes[0][0]).toBe(
        `/api/v1/photos/assets/${captured[0].asset_id}/${hidden ? "unhide" : "hide"}`,
      );
      expect(
        writes.every(([, options]) => new Headers(options.headers).get("If-Match") === "7"),
      ).toBe(true);
    } else {
      expect(photos.trashTargets).toEqual(captured);
      expect(photos.selection.selectedIDs.size).toBe(65);
      expect(photos.error).toBe(outcome === "failure" ? "Eligibility unavailable" : "");
    }
    photos.dispose();
  },
);

it("clears captured edits and selection when refresh finds no eligible photos", async () => {
  const captured = photo(1001),
    photos = new Photos("scoped", vi.fn());
  photos.items = [photo(1)];
  photos.started = true;
  photos.allResults = true;
  photos.selection = { selectedIDs: new Set([captured.asset_id]), anchorID: captured.asset_id };
  photos.trashTargets = [captured];
  photos.authored.targets = [preparedPhoto(captured.node_id)];
  const fetcher = vi.fn(async (_url: string, _init: RequestInit) => response([]));
  stubPhotoFetch(fetcher);
  expect(await photos.refresh()).toBe(true);
  expect(photos.authored.targets).toEqual([]);
  expect(photos.authored.concealed).toBe(false);
  expect([...photos.selectedIDs]).toEqual([]);
  expect(photos.trashTargets).toEqual([]);
  expect(photos.allResults).toBe(false);
  expect(photos.scope()).toEqual({ asset_ids: [] });
  expect(fetcher).toHaveBeenCalledTimes(2);
  expect(JSON.parse(String(fetcher.mock.calls[1][1].body)).query.filters.asset_ids).toEqual([
    captured.asset_id,
  ]);
  photos.dispose();
});

it.each([
  { kind: "hide", partial: true },
  { kind: "trash", partial: true },
  { kind: "trash", partial: false },
])(
  "$kind writes keep failures, position and pending targets after failed refresh, partial=$partial",
  async ({ kind, partial }) => {
    let finish!: (response: Response) => void;
    let writeSignal: AbortSignal | undefined;
    let readSignal: AbortSignal | undefined;
    const fetcher = vi
      .fn()
      .mockResolvedValueOnce(response([photo(1), photo(2), photo(3)]))
      .mockImplementationOnce((_url, options: RequestInit) => {
        readSignal = options.signal!;
        return new Promise((resolve) => (finish = resolve));
      })
      .mockImplementationOnce(async (_url, options: RequestInit) => {
        writeSignal = options.signal!;
        return Response.json({ id: "photo-1", revision: 2 });
      });
    if (partial)
      fetcher.mockResolvedValueOnce(
        new Response(JSON.stringify({ detail: "Photo changed" }), { status: 412 }),
      );
    fetcher.mockResolvedValueOnce(
      new Response(JSON.stringify({ detail: "Listing unavailable" }), { status: 503 }),
    );
    stubPhotoFetch(fetcher);
    const photos = new Photos("scoped", vi.fn());
    await photos.loadMore();
    photos.total = 7;
    photos.selection = {
      selectedIDs: new Set(partial ? ["photo-1", "photo-2"] : ["photo-1"]),
      anchorID: "photo-1",
    };
    photos.trashTargets = partial ? [photo(1), photo(2)] : [photo(1)];
    photos.scrollTop = 480;
    const oldRead = photos.refresh();
    const restore = vi.fn(async () => {});
    const write =
      kind === "trash"
        ? photos.trashSelected(() => restore)
        : photos.setHidden("photo-1", () => restore);
    if (kind === "trash") expect(await write).toBe(!partial);
    else await write;
    expect(readSignal?.aborted).toBe(true);
    expect(writeSignal).toBeDefined();
    expect(writeSignal?.aborted).toBe(false);
    finish(response([photo(1), photo(2), photo(3)]));
    await oldRead;
    expect(photos.items.map((item) => item.asset_id)).toEqual(["photo-2", "photo-3"]);
    expect([...photos.selection.selectedIDs]).toEqual(partial ? ["photo-2"] : []);
    expect(photos.trashTargets.map((item) => item.asset_id)).toEqual(partial ? ["photo-2"] : []);
    expect(photos.total).toBe(6);
    expect(photos.scrollTop).toBe(480);
    expect(restore).toHaveBeenCalledOnce();
    expect(kind === "trash" ? photos.trashError : photos.actionError).toBe(
      partial ? (kind === "trash" ? "Photo changed" : "1 photo failed: Photo changed") : "",
    );
    expect(photos.error).toBe("Listing unavailable");
    fetcher.mockResolvedValueOnce(response([photo(2), photo(3)]));
    await photos.retry();
    expect(kind === "trash" ? photos.trashError : photos.actionError).toBe(
      partial ? (kind === "trash" ? "Photo changed" : "1 photo failed: Photo changed") : "",
    );
    photos.dispose();
  },
);

it.each(["unhide", "trash"])(
  "notifies after a pending %s finishes on a disposed Hidden store",
  async (kind) => {
    let finish!: (response: Response) => void;
    let signal: AbortSignal | undefined;
    const fetcher = vi.fn((_url: string, options: RequestInit) => {
      signal = options.signal!;
      return new Promise<Response>((resolve) => (finish = resolve));
    });
    stubPhotoFetch(fetcher);
    const photos = new Photos("scoped", vi.fn(), true);
    photos.items = [photo(1), photo(2)];
    photos.started = true;
    photos.selectLoaded();
    const changed = vi.fn();
    const write =
      kind === "unhide"
        ? photos.setHidden("photo-1", undefined, changed)
        : photos.trashSelected(undefined, changed);
    photos.dispose();
    expect(signal?.aborted).toBe(false);
    finish(Response.json({ id: "photo-1", revision: 2 }));
    await vi.waitFor(() => expect(fetcher).toHaveBeenCalledTimes(2));
    finish(Response.json({ id: "photo-2", revision: 2 }));
    await write;
    expect(changed).toHaveBeenCalledOnce();
    expect(fetcher.mock.calls.map(([url]) => url)).toEqual([
      `/api/v1/photos/assets/photo-1/${kind}`,
      `/api/v1/photos/assets/photo-2/${kind}`,
    ]);
  },
);

it("bounds selection writes, rejects unconfirmed success and guards overlapping actions", async () => {
  const timers: AbortController[] = [];
  vi.spyOn(AbortSignal, "timeout").mockImplementation(() => {
    const timer = new AbortController();
    timers.push(timer);
    return timer.signal;
  });
  let finish!: (response: Response) => void;
  const fetcher = vi
    .fn()
    .mockResolvedValueOnce(response([photo(1)]))
    .mockImplementationOnce(() => new Promise((resolve) => (finish = resolve)))
    .mockResolvedValueOnce(response([photo(1)]));
  stubPhotoFetch(fetcher);
  const photos = new Photos("scoped", vi.fn());
  await photos.loadMore();
  photos.selectLoaded();
  const write = photos.setHidden("photo-1");
  await photos.setQuery({ ...photos.query, text: "harbor" });
  expect(photos.query.text).toBe("");
  expect([...photos.selection.selectedIDs]).toEqual(["photo-1"]);
  await photos.setHidden("photo-1");
  expect(await photos.trashSelected()).toBe(false);
  expect(fetcher).toHaveBeenCalledTimes(2);
  timers[0].abort(new DOMException("Timed out", "TimeoutError"));
  finish(Response.json({ id: "photo-1", revision: 2 }));
  await write;
  expect(photos.actionError).toContain("Timed out");
  expect(photos.hiding).toBe(false);
  fetcher
    .mockResolvedValueOnce(Response.json({ id: "photo-2", revision: 2 }))
    .mockResolvedValueOnce(response([photo(1)]));
  await photos.setHidden("photo-1");
  expect(photos.items).toHaveLength(1);
  expect(photos.actionError).toContain("did not confirm");
  expect(photos.hiding).toBe(false);
  photos.dispose();
});

it("reports unresolved visibility selections before sending requests", async () => {
  const fetcher = vi.fn();
  stubPhotoFetch(fetcher);
  const photos = new Photos("scoped", vi.fn());
  photos.items = [photo(1)];
  photos.selectLoaded();
  photos.selection.selectedIDs.add("unloaded");
  const report = vi.fn();
  await photos.setHidden("photo-1", undefined, undefined, report);
  expect(photos.actionError).toContain("Load and select");
  expect(report).toHaveBeenCalledWith(photos.actionError);
  expect(fetcher).not.toHaveBeenCalled();
  photos.dispose();
});

it.each([false, true])(
  "looks up direct photos without replacing loaded results, hidden=%s",
  async (hidden) => {
    const item = photo(1);
    const fetcher = vi.fn().mockResolvedValueOnce(response([photo(2)]));
    vi.stubGlobal("fetch", fetcher);
    const photos = new Photos("scoped", vi.fn(), hidden);
    photos.items = [item];
    expect((await photos.lookup("photo-2", new AbortController().signal)).asset_id).toBe("photo-2");
    expect(photos.items).toEqual([item]);
    const fresh = { ...item, content_version_id: "new-version" };
    fetcher.mockResolvedValueOnce(response([fresh]));
    expect(
      (await photos.lookup(item.asset_id, new AbortController().signal)).content_version_id,
    ).toBe("new-version");
    expect(photos.items[0]).toEqual(item);
    expect(JSON.parse(fetcher.mock.calls[0][1].body).query.filters.asset_ids).toEqual(["photo-2"]);
    expect(JSON.parse(fetcher.mock.calls[0][1].body).hidden).toBe(hidden);
    expect(fetcher).toHaveBeenCalledTimes(2);
    photos.dispose();
  },
);

it.each([
  { hidden: false, status: 401, calls: 3 },
  { hidden: false, status: 403, calls: 0 },
  { hidden: true, status: 401, calls: 3 },
  { hidden: true, status: 403, calls: 3 },
])(
  "retains prepared preview slots and applies access cleanup for lookup, preparation and original reads, hidden=$hidden status=$status",
  async ({ hidden, status, calls }) => {
    const fetcher = vi
      .fn()
      .mockResolvedValueOnce(
        new Response(JSON.stringify({ state: "ready", generation_id: "fit-generation" })),
      );
    stubPhotoFetch(fetcher);
    const onauth = vi.fn();
    const photos = new Photos("scoped", onauth, hidden);
    const item = photo(1);
    const signal = new AbortController().signal;
    const slot = await photos.preview(item, "fit", signal);
    expect(item.previews.fit).toEqual(slot);
    expect(JSON.parse(fetcher.mock.calls[0][1].body).hidden).toBe(hidden);
    expect(await photos.preview(item, "fit", signal)).toEqual(slot);
    expect(fetcher).toHaveBeenCalledOnce();
    for (const operation of [
      () => photos.lookup(item.asset_id, signal),
      () => photos.preview(item, "large", signal),
    ]) {
      fetcher.mockResolvedValueOnce(
        new Response(JSON.stringify({ detail: "Session expired" }), { status }),
      );
      await expect(operation()).rejects.toMatchObject({ status });
    }
    fetcher.mockClear().mockImplementation(async (url: string) =>
      url === "/api/v1/photos/assets/query"
        ? Response.json({ code: "hidden_locked", detail: "Session expired" }, { status })
        : Response.json({
            id: item.node_id,
            kind: "file",
            current_version_id: item.content_version_id,
            blob_hash: "a".repeat(64),
            size: 10,
            mime_type: "image/jpeg",
            revision: 1,
            name: item.name,
          }),
    );
    const read = vi
      .spyOn(download, "readVerifiedPreview")
      .mockResolvedValue({ kind: "image", url: "blob:original", mediaType: "image/jpeg" });
    await expect(photos.original(item, signal)).rejects.toMatchObject({
      status,
      code: "hidden_locked",
    });
    expect(fetcher.mock.calls.map(([url]) => url)).toEqual(["/api/v1/photos/assets/query"]);
    expect(read).not.toHaveBeenCalled();
    expect(onauth).toHaveBeenCalledTimes(calls);
    photos.dispose();
  },
);

it("reports locked Hidden access when Undo cannot restore a photo edit", async () => {
  const fetcher = vi
    .fn()
    .mockResolvedValueOnce(
      Response.json(
        { detail: "Unlock Hidden to undo this photo edit", code: "hidden_locked" },
        { status: 403 },
      ),
    );
  stubPhotoFetch(fetcher);
  const onauth = vi.fn(),
    photos = new Photos("scoped", onauth, true);
  photos.authored.receiptID = "edited-before-hide";
  await photos.authored.undo(vi.fn());
  expect(fetcher).toHaveBeenCalledOnce();
  expect(fetcher.mock.calls[0][0]).toBe("/api/v1/photos/authored/edited-before-hide/undo");
  expect(onauth).toHaveBeenCalledOnce();
  expect(photos.authored.receiptID).toBe("edited-before-hide");
  expect(photos.authored.error).toBe("Unlock Hidden to undo this photo edit");
  photos.dispose();
});

it.each([
  "display",
  "excluded",
  "version",
  "download-display",
  "download-node",
  "download-version",
  "download-excluded",
  "download-error",
  "download-auth",
  "download-abort",
  "download-success",
])("checks original photo binding for %s without adopting stale results", async (scenario) => {
  const old = photo(1),
    current = {
      ...old,
      display_file_id: "other-file",
      node_id: 2,
      content_version_id: "other-version",
    };
  const onauth = vi.fn(),
    photos = new Photos("scoped", onauth);
  photos.items = [old];
  const lookup = vi.spyOn(photos, "lookup");
  if (scenario === "display") lookup.mockResolvedValue(current);
  else if (scenario === "version") lookup.mockResolvedValue(old);
  else
    lookup.mockRejectedValue(new APIError("This photo is no longer in Library.", 404, "not_found"));
  const fetcher = vi.fn(
    async () =>
      new Response(
        JSON.stringify({
          id: 1,
          kind: "file",
          current_version_id: old.content_version_id,
          blob_hash: "a".repeat(64),
          size: 10,
          mime_type: "image/jpeg",
          revision: 1,
          name: old.name,
        }),
      ),
  );
  stubPhotoFetch(fetcher);
  const read = vi
    .spyOn(download, "readVerifiedPreview")
    .mockResolvedValue({ kind: "image", url: "blob:original", mediaType: "image/jpeg" });
  if (scenario.startsWith("download-")) {
    Object.defineProperty(URL, "revokeObjectURL", { configurable: true, value: vi.fn() });
    lookup.mockResolvedValue(old);
    let finish!: (result: { kind: "image"; url: string; mediaType: string }) => void;
    read.mockImplementationOnce(() => new Promise((resolve) => (finish = resolve)));
    const controller = new AbortController(),
      original = photos.original(old, controller.signal);
    await vi.waitFor(() => expect(read).toHaveBeenCalledOnce());
    if (scenario === "download-display")
      lookup.mockResolvedValue({ ...old, display_file_id: "other-file" });
    else if (scenario === "download-node") lookup.mockResolvedValue({ ...old, node_id: 2 });
    else if (scenario === "download-version")
      lookup.mockResolvedValue({ ...old, content_version_id: "other-version" });
    else if (scenario === "download-excluded")
      lookup.mockRejectedValue(new APIError("Excluded", 404, "not_found"));
    else if (scenario === "download-error") lookup.mockRejectedValue(new Error("Lookup failed"));
    else if (scenario === "download-auth") {
      lookup.mockRestore();
      fetcher.mockResolvedValue(
        new Response(JSON.stringify({ detail: "Session expired" }), { status: 401 }),
      );
    } else if (scenario === "download-abort") controller.abort();
    const settled =
      scenario === "download-success"
        ? expect(original).resolves.toBe("blob:original")
        : scenario === "download-error"
          ? expect(original).rejects.toThrow("Lookup failed")
          : scenario === "download-auth"
            ? expect(original).rejects.toMatchObject({ status: 401 })
            : scenario === "download-abort"
              ? expect(original).rejects.toMatchObject({ name: "AbortError" })
              : expect(original).rejects.toMatchObject({
                  status: 409,
                  code: "photo_display_changed",
                });
    finish({ kind: "image", url: "blob:original", mediaType: "image/jpeg" });
    await settled;
    if (scenario === "download-success") expect(URL.revokeObjectURL).not.toHaveBeenCalled();
    else expect(URL.revokeObjectURL).toHaveBeenCalledExactlyOnceWith("blob:original");
    expect(onauth).toHaveBeenCalledTimes(scenario === "download-auth" ? 1 : 0);
    expect(photos.items).toEqual([old]);
    return;
  }
  if (scenario === "version")
    fetcher.mockResolvedValue(new Response(JSON.stringify({ current_version_id: "changed" })));
  await expect(photos.original(old, new AbortController().signal)).rejects.toMatchObject({
    status: 409,
    code: "photo_display_changed",
  });
  expect(photos.items).toEqual([old]);
  expect(fetcher).toHaveBeenCalledTimes(scenario === "version" ? 1 : 0);
  expect(read).not.toHaveBeenCalled();
  if (scenario === "display") {
    fetcher.mockResolvedValue(
      new Response(
        JSON.stringify({
          id: 2,
          kind: "file",
          current_version_id: current.content_version_id,
          blob_hash: "b".repeat(64),
          size: 10,
          mime_type: "image/jpeg",
          revision: 1,
          name: current.name,
        }),
      ),
    );
    expect(await photos.original(current, new AbortController().signal)).toBe("blob:original");
    expect(read.mock.calls[0]![1].nodeID).toBe(2);
  }
});

it.each(["success", "failure", "expired", "invalid_photo_cursor", "cancel"])(
  "pages one GPS collection and resumes its accepted cursor after %s",
  async (outcome) => {
    let finish!: (value: Response) => void;
    const located = mapPhoto;
    const query = {
      ...photoQuery,
      filters: {
        capture_after: "2024-01-01",
        gps_bounds: { south: "-90", west: "-180", north: "90", east: "180" },
      },
    };
    const fetcher = vi
      .fn()
      .mockResolvedValueOnce(response([located(2)], "second"))
      .mockImplementationOnce(() => new Promise((resolve) => (finish = resolve)));
    vi.stubGlobal("fetch", fetcher);
    const photos = new Photos("scoped", vi.fn(), false, query, { projection: "map" });
    const pending = photos.resume();
    await vi.waitFor(() => expect(photos.items.map((row) => row.asset_id)).toEqual(["photo-2"]));
    expect(photos.loading).toBe(true);
    photos.selectLoaded();
    if (outcome === "cancel") photos.cancelPending();
    const rejected = outcome === "expired" || outcome === "invalid_photo_cursor";
    finish(
      outcome === "failure"
        ? new Response("{}", { status: 503 })
        : rejected
          ? Response.json(
              { code: outcome === "expired" ? "cursor_expired" : outcome },
              { status: 422 },
            )
          : response([located(1), located(3)]),
    );
    await pending;
    if (outcome !== "success") {
      if (rejected) fetcher.mockResolvedValueOnce(response([located(2)], "second"));
      fetcher.mockResolvedValueOnce(response([located(1), located(3)]));
      await photos.retry();
    }
    expect(photos.items.map((row) => row.asset_id)).toEqual(["photo-2", "photo-1", "photo-3"]);
    expect(photos.total).toBe(3);
    expect(photos.error).toBe("");
    expect(JSON.parse(fetcher.mock.calls[0]![1].body)).toMatchObject({ query, projection: "map" });
    if (outcome === "failure" || outcome === "cancel")
      expect(JSON.parse(fetcher.mock.calls[2]![1].body).cursor).toBe("second");
    if (rejected)
      expect(fetcher.mock.calls.map(([, init]) => JSON.parse(init.body).cursor)).toEqual([
        undefined,
        "second",
        undefined,
        "second",
      ]);
    photos.dispose();
  },
);

it("marks the append origin until items are replaced", async () => {
  const photos = new Photos("scoped", vi.fn(), false, photoQuery, { projection: "map" });
  const previous = [mapPhoto(1)];
  photos.items = previous;
  photos.started = true;
  photos.cursor = "next";
  vi.stubGlobal("fetch", vi.fn().mockResolvedValue(response([mapPhoto(2)])));
  await photos.loadMore();
  expect(photos.appendedFrom).toBe(previous);
  expect(previous).toEqual([mapPhoto(1)]);
  expect(photos.items).toHaveLength(2);
  photos.items = photos.items.map((row) => ({ ...row, latitude: 3 }));
  expect(photos.appendedFrom).toBeUndefined();
  photos.dispose();
});

it("deduplicates appended IDs without rescanning retained or replaced items", async () => {
  const photos = new Photos("scoped", vi.fn(), false, photoQuery, { projection: "map" });
  const previous = [mapPhoto(1)];
  photos.items = previous;
  photos.started = true;
  photos.cursor = "next";
  const scans = vi.fn(() => "photo-1");
  Object.defineProperty(previous[0], "asset_id", { get: scans });
  const fetcher = vi
    .fn()
    .mockResolvedValueOnce(response([mapPhoto(1), mapPhoto(2)], "last"))
    .mockResolvedValueOnce(response([mapPhoto(2), mapPhoto(3), mapPhoto(3)]));
  vi.stubGlobal("fetch", fetcher);
  await photos.loadMore();
  expect(scans).not.toHaveBeenCalled();
  expect(photos.items.map((row) => row.asset_id)).toEqual(["photo-1", "photo-2", "photo-3"]);
  const rows = [mapPhoto(2), mapPhoto(4)];
  photos.items = rows;
  const replacementScans = vi.fn(() => "photo-2");
  Object.defineProperty(rows[0], "asset_id", { get: replacementScans });
  photos.cursor = "replacement-tail";
  fetcher.mockResolvedValueOnce(
    response([mapPhoto(1), mapPhoto(2), mapPhoto(3), mapPhoto(4), mapPhoto(5), mapPhoto(5)]),
  );
  await photos.loadMore();
  expect(replacementScans).not.toHaveBeenCalled();
  expect(photos.rowByID("photo-4")).toBe(rows[1]);
  expect(photos.rowByID("photo-1")?.asset_id).toBe("photo-1");
  expect(photos.items.map((row) => row.asset_id)).toEqual([
    "photo-2",
    "photo-4",
    "photo-1",
    "photo-3",
    "photo-5",
  ]);
  photos.dispose();
});

it("routes Map Reload authentication failures through the store handler", async () => {
  const onauth = vi.fn();
  const photos = new Photos("expired", onauth, false, photoQuery, { projection: "map" });
  photos.items = [mapPhoto(1)];
  photos.started = true;
  const fetcher = vi
    .fn()
    .mockResolvedValue(Response.json({ code: "unauthorized" }, { status: 401 }));
  vi.stubGlobal("fetch", fetcher);
  await expect(photos.reload("photo-1", new AbortController().signal)).rejects.toMatchObject({
    status: 401,
  });
  expect(onauth).toHaveBeenCalledTimes(1);
  expect(onauth).toHaveBeenCalledWith(expect.objectContaining({ status: 401 }));
  expect(JSON.parse(fetcher.mock.calls[0]![1].body).projection).toBe("map");
  photos.dispose();
});

it("refreshes the complete GPS query when its accepted population grows", async () => {
  const rows = Array.from({ length: 250 }, (_, index) => mapPhoto(index + 1));
  const photos = new Photos("scoped", vi.fn(), false, photoQuery, { projection: "map" });
  photos.items = rows;
  photos.started = true;
  photos.total = 250;
  const fetcher = vi.fn();
  fetcher
    .mockResolvedValueOnce(
      Response.json({ items: [], map_items: rows, total: 251, next_cursor: "last" }),
    )
    .mockResolvedValueOnce(Response.json({ items: [], map_items: [mapPhoto(251)], total: 251 }));
  vi.stubGlobal("fetch", fetcher);
  await photos.refresh();
  expect(photos.items).toHaveLength(251);
  expect(photos.total).toBe(251);
  expect(photos.cursor).toBeUndefined();
  expect(photos.loading).toBe(false);
  photos.dispose();
});

it.each(["complete", "partial", "rejected", "uncertain"])(
  "reconciles Map trash without restarting confirmed pages, %s",
  async (outcome) => {
    let finish!: (value: Response) => void;
    const photos = new Photos("scoped", vi.fn(), false, photoQuery, { projection: "map" });
    photos.items = [mapPhoto(1), mapPhoto(2)];
    photos.started = true;
    photos.total = outcome === "partial" ? 3 : 2;
    photos.selectLoaded(["photo-1"]);
    const fetcher = vi.fn();
    if (outcome === "partial") {
      photos.cursor = "remaining";
      fetcher.mockImplementationOnce(() => new Promise((resolve) => (finish = resolve)));
    }
    fetcher.mockResolvedValueOnce(
      outcome === "rejected"
        ? Response.json({ detail: "Photo changed" }, { status: 412 })
        : outcome === "uncertain"
          ? Response.json({ detail: "Write unavailable" }, { status: 503 })
          : Response.json({ id: "photo-1", revision: 2 }),
    );
    if (outcome === "partial") fetcher.mockResolvedValueOnce(response([mapPhoto(3)]));
    if (outcome === "uncertain")
      fetcher
        .mockResolvedValueOnce(Response.json({ items: [], map_items: [mapPhoto(2)], total: 1 }))
        .mockResolvedValueOnce(response([], undefined, true));
    if (outcome === "rejected")
      fetcher.mockResolvedValueOnce(
        Response.json({ items: [], map_items: [mapPhoto(1), mapPhoto(2)], total: 2 }),
      );
    vi.stubGlobal("fetch", fetcher);
    const pending = outcome === "partial" ? photos.loadMore() : undefined;
    await photos.trashSelected();
    if (outcome === "partial") {
      finish(response([mapPhoto(1)]));
      await pending;
      await vi.waitFor(() => expect(photos.loading).toBe(false));
      expect(JSON.parse(fetcher.mock.calls[2]![1].body).cursor).toBe("remaining");
    }
    expect(photos.items.map((row) => row.asset_id)).toEqual(
      outcome === "rejected"
        ? ["photo-1", "photo-2"]
        : outcome === "partial"
          ? ["photo-2", "photo-3"]
          : ["photo-2"],
    );
    expect(photos.total).toBe(outcome === "partial" || outcome === "rejected" ? 2 : 1);
    expect([...photos.selection.selectedIDs]).toEqual(outcome === "rejected" ? ["photo-1"] : []);
    expect(fetcher).toHaveBeenCalledTimes(
      outcome === "partial" || outcome === "uncertain" ? 3 : outcome === "rejected" ? 2 : 1,
    );
    photos.dispose();
  },
);

it("replaces a ranked Map snapshot after trashing one of its photos", async () => {
  const fetcher = vi.fn(async (url: string, init: RequestInit) => {
    if (url.endsWith("/photos/assets/query")) {
      const request = JSON.parse(init.body as string);
      expect(request.snapshot_id).toBeUndefined();
      return Response.json({
        items: [],
        map_items: [mapPhoto(2)],
        total: 1,
        snapshot_id: "replacement-snapshot",
      });
    }
    return Response.json({ id: "photo-1", revision: 2 });
  });
  stubPhotoFetch(fetcher);
  const photos = new Photos(
    "scoped",
    vi.fn(),
    false,
    { ...photoQuery, mode: "hybrid", text: "sunset" },
    { projection: "map" },
  );
  photos.items = [mapPhoto(1), mapPhoto(2)];
  photos.started = true;
  photos.total = 2;
  photos.snapshotID = "accepted-snapshot";
  photos.selectLoaded(["photo-1"]);

  await expect(photos.trashSelected()).resolves.toBe(true);

  expect(photos.snapshotID).toBe("replacement-snapshot");
  expect(photos.items.map((row) => row.asset_id)).toEqual(["photo-2"]);
  expect(fetcher).toHaveBeenCalledTimes(2);
  photos.dispose();
});

it("resumes an interrupted Map page after Reload", async () => {
  let finish!: (value: Response) => void;
  const query = {
    ...photoQuery,
    filters: { gps_bounds: { south: "-90", west: "-180", north: "90", east: "180" } },
  };
  const fetcher = vi.fn();
  fetcher.mockResolvedValueOnce(response([mapPhoto(1)], "second"));
  fetcher
    .mockImplementationOnce(() => new Promise((resolve) => (finish = resolve)))
    .mockResolvedValueOnce(response([{ ...mapPhoto(1), revision: 2 }]))
    .mockResolvedValueOnce(response([mapPhoto(2)]))
    .mockResolvedValueOnce(response([photo(1)]));
  stubPhotoFetch(fetcher);
  const photos = new Photos("scoped", vi.fn(), false, query, { projection: "map" });
  const pending = photos.resume();
  await vi.waitFor(() => expect(finish).toBeTypeOf("function"));
  expect(photos.started).toBe(true);
  await photos.reload("photo-1", new AbortController().signal);
  finish(response([mapPhoto(3)]));
  await pending;
  await vi.waitFor(() => expect(photos.loading).toBe(false));
  expect(photos.items.map((row) => row.asset_id)).toEqual(["photo-1", "photo-2"]);
  expect(photos.cursor).toBeUndefined();
  expect(JSON.parse(fetcher.mock.calls[3]![1].body).cursor).toBe("second");
  photos.dispose();
});

it("reloads one photo without requesting stack paging", async () => {
  const fetcher = vi.fn().mockResolvedValueOnce(response([photo(1)]));
  stubPhotoFetch(fetcher);
  const photos = new Photos("scoped", vi.fn());
  photos.items = [photo(1)];
  await photos.reload("photo-1", new AbortController().signal);
  const request = JSON.parse(fetcher.mock.calls[0]![1].body);
  expect(request.query.filters.asset_ids).toEqual(["photo-1"]);
  expect(request.stacks).toBe(false);
  photos.dispose();
});

it.each(["fresh", "unlocated", "missing", "aborted"])(
  "reconciles a compact Reload with current membership, %s",
  async (outcome) => {
    const member = outcome === "fresh";
    const fresh = { ...photo(1), name: "Fresh photo.jpg", content_version_id: "fresh-version" };
    const summary = {
      rotation: 0 as const,
      asset_id: fresh.asset_id,
      display_file_id: fresh.display_file_id,
      revision: 2,
      name: fresh.name,
      capture_time: fresh.capture_time,
      file_modified_time: null,
      width_px: 600,
      height_px: 400,
      latitude: 3,
      longitude: 12,
      previews: { grid: { state: "missing" as const } },
    };
    let finish!: (value: Response) => void;
    const fetcher = vi.fn();
    if (outcome === "aborted")
      fetcher.mockImplementationOnce(() => new Promise((resolve) => (finish = resolve)));
    else
      fetcher.mockResolvedValueOnce(
        Response.json({ items: [], map_items: member ? [summary] : [], total: member ? 1 : 0 }),
      );
    if (outcome !== "missing" && outcome !== "aborted")
      fetcher.mockResolvedValueOnce(Response.json({ items: [fresh], total: 1 }));
    else if (outcome === "missing")
      fetcher.mockResolvedValueOnce(Response.json({ items: [], total: 0 }));
    vi.stubGlobal("fetch", fetcher);
    const query = {
      ...photoQuery,
      filters: { gps_bounds: { south: "-90", west: "-180", north: "90", east: "180" } },
    };
    const photos = new Photos("scoped", vi.fn(), false, query, { projection: "map" });
    photos.items = [
      { ...summary, name: "Original photo.jpg", latitude: 0 },
      { ...summary, asset_id: "photo-2" },
    ];
    photos.started = true;
    photos.total = 2;
    photos.selectLoaded();
    const original = photos.items[0];
    const controller = new AbortController();
    const reload = photos.reload("photo-1", controller.signal);
    if (outcome === "aborted") {
      controller.abort();
      finish(Response.json({ items: [], map_items: [summary], total: 1 }));
      await expect(reload).rejects.toMatchObject({ name: "AbortError" });
      expect(photos.items[0]).toEqual(original);
      photos.dispose();
      return;
    }
    if (outcome === "missing")
      await expect(reload).rejects.toMatchObject({ status: 404, code: "not_found" });
    else expect(await reload).toEqual(fresh);
    expect(photos.items.map((row) => row.asset_id)).toEqual(
      member ? ["photo-1", "photo-2"] : ["photo-2"],
    );
    expect(photos.total).toBe(member ? 2 : 1);
    expect([...photos.selection.selectedIDs]).toEqual(
      member ? ["photo-1", "photo-2"] : ["photo-2"],
    );
    if (member) expect(photos.items[0]).toEqual(summary);
    expect(fetcher).toHaveBeenCalledTimes(2);
    photos.dispose();
  },
);

it("keeps a fresh Map Reload row when an older replacement finishes late", async () => {
  let finish!: (value: Response) => void;
  const fresh = { ...mapPhoto(1), revision: 2 };
  const fetcher = vi
    .fn()
    .mockImplementationOnce(() => new Promise((resolve) => (finish = resolve)))
    .mockResolvedValueOnce(response([fresh]))
    .mockResolvedValueOnce(response([photo(1)]))
    .mockResolvedValueOnce(response([fresh, mapPhoto(2)]));
  vi.stubGlobal("fetch", fetcher);
  const photos = new Photos("scoped", vi.fn(), false, photoQuery, { projection: "map" });
  photos.items = [mapPhoto(1), mapPhoto(2)];
  photos.started = true;
  photos.total = 2;
  photos.cursor = "next";
  photos.selectLoaded(["photo-2"]);
  const refresh = photos.refresh();
  expect(await photos.reload("photo-1", new AbortController().signal)).toEqual(photo(1));
  finish(Response.json({ items: [photo(1)], total: 1 }));
  await refresh;
  expect(photos.items[0]).toEqual(fresh);
  expect(photos.items.map((row) => row.asset_id)).toEqual(["photo-1", "photo-2"]);
  expect(photos.error).toBe("Photo list changed. Retry to finish loading.");
  expect(photos.cursor).toBe("next");
  expect([...photos.selection.selectedIDs]).toEqual(["photo-2"]);
  await photos.retry();
  expect(photos.items[0]).toEqual(fresh);
  expect(photos.error).toBe("");
  photos.dispose();
});

it.each(["deselected anchor", "displaced selection"])(
  "reconciles selection across refresh: %s",
  async (kind) => {
    if (kind === "deselected anchor") {
      const items = [photo(1), photo(2), photo(3)];
      vi.stubGlobal("fetch", vi.fn().mockResolvedValue(response(items)));
      const photos = new Photos("scoped", vi.fn());
      photos.items = items;
      const ids = items.map((item) => item.asset_id);
      photos.select(ids[0], new MouseEvent("click"), ids);
      photos.select(ids[1], new MouseEvent("click", { ctrlKey: true }), ids);
      photos.select(ids[1], new MouseEvent("click", { ctrlKey: true }), ids);
      await photos.refresh();
      expect(photos.selection.anchorID).toBe(ids[1]);
      photos.select(ids[2], new MouseEvent("click", { shiftKey: true }), ids);
      expect([...photos.selection.selectedIDs]).toEqual(ids);
      return;
    }
    const fetcher = vi
      .fn()
      .mockResolvedValueOnce(response([photo(2)], "next"))
      .mockResolvedValueOnce(response([]));
    stubPhotoFetch(fetcher);
    const photos = new Photos("scoped", vi.fn());
    photos.items = [photo(1)];
    photos.selection = { selectedIDs: new Set(["photo-1", "off-page"]), anchorID: undefined };
    photos.selectLoaded();
    expect([...photos.selection.selectedIDs]).toEqual(["photo-1"]);
    await photos.refresh();
    expect(photos.selection.selectedIDs.size).toBe(0);
    expect(fetcher).toHaveBeenCalledTimes(2);
    photos.selectAllResults();
    fetcher.mockResolvedValueOnce(response([photo(3)], "next"));
    await photos.refresh();
    expect(photos.scope()).toEqual({ query: photoQuery });
    expect([...photos.selection.selectedIDs]).toEqual(["photo-3"]);
    photos.selectLoaded();
    expect(photos.allResults).toBe(false);
    expect(photos.scope()).toEqual({ asset_ids: ["photo-3"] });
  },
);

it("keeps album scope and a pending timeline request through a sort change", async () => {
  let finish!: (page: snapshots.PhotoTimelineCounts) => void;
  const counts = vi
    .spyOn(snapshots, "fetchPhotoTimeline")
    .mockImplementation(() => new Promise((resolve) => (finish = resolve)));
  const fetcher = vi.fn(async () => response([photo(1)]));
  stubPhotoFetch(fetcher);
  const photos = new Photos("scoped", vi.fn(), false, {
    ...photoQuery,
    filters: { set_ids: ["album"] },
    sort: { field: "added_time", direction: "desc" },
  });
  void photos.loadTimeline();
  await vi.waitFor(() => expect(counts).toHaveBeenCalledOnce());
  expect(counts.mock.calls[0]![1].filters).toEqual({ set_ids: ["album"] });
  await photos.setSort({ field: "import_time", direction: "desc" });
  const sent = JSON.parse(
    (fetcher.mock.calls.at(-1) as unknown as [string, RequestInit])[1].body as string,
  ).query;
  expect(sent).toMatchObject({ filters: { set_ids: ["album"] }, sort: { field: "import_time" } });
  photos.selectAllResults();
  expect(photos.scope().query?.filters).toEqual({ set_ids: ["album"] });
  expect(counts.mock.calls[0]![2].aborted).toBe(false);
  expect(photos.timelineLoading).toBe(true);
  finish(photoTimelineCounts([["2024-02-29", 1]]));
  await vi.waitFor(() => expect(photos.timeline?.total).toBe(1));
  expect(photos.timelineLoading).toBe(false);
  expect(counts).toHaveBeenCalledOnce();
  photos.dispose();
});

it("refuses to hide when the whole query is selected", async () => {
  const fetcher = vi.fn();
  stubPhotoFetch(fetcher);
  const photos = new Photos("scoped", vi.fn());
  photos.items = [photo(1), photo(2)];
  photos.started = true;
  photos.total = 500;
  photos.selectAllResults();
  const report = vi.fn();
  await photos.setHidden("photo-1", undefined, undefined, report);
  expect(report).toHaveBeenCalledWith(
    "Hide changes loaded photos only. Choose Select loaded photos first.",
  );
  expect(fetcher).not.toHaveBeenCalled();
  expect(photos.allResults).toBe(true);
  photos.dispose();
});

it("publishes and pages rows before optional counts, and isolates count retry, cancellation and stale scopes", async () => {
  const counts: { request: any; signal: AbortSignal; finish: (value: Response) => void }[] = [];
  const rows = vi
    .fn()
    .mockResolvedValueOnce(response([photo(1)], "next"))
    .mockResolvedValueOnce(response([photo(2)], "later"));
  vi.stubGlobal("fetch", (url: string, init: RequestInit) => {
    const request = JSON.parse(init.body as string);
    if (request.page_size !== 1) return rows(url, init);
    return new Promise<Response>((finish) =>
      counts.push({ request, signal: init.signal!, finish }),
    );
  });
  const photos = new Photos("scope", vi.fn());
  photos.filtersOpen = true;
  await photos.loadMore();
  expect(photos.items.map((item) => item.asset_id)).toEqual(["photo-1"]);
  expect(photos.loading).toBe(false);
  expect(photos.facetsLoading).toBe(true);
  await photos.loadMore();
  expect(photos.items).toHaveLength(2);
  expect(photos.cursor).toBe("later");
  expect(rows.mock.calls.map((call) => JSON.parse(call[1].body).facets)).toEqual([[], []]);
  photos.cancelPending();
  expect(counts[0].signal.aborted).toBe(true);
  photos.resume();
  expect(counts).toHaveLength(2);
  counts[0].finish(new Response(JSON.stringify({ facets: [{ ...facet, total: 99 }] })));
  counts[1].finish(
    new Response(
      JSON.stringify({ items: [photo(99)], total: 99, next_cursor: "wrong", facets: [facet] }),
    ),
  );
  await vi.waitFor(() => expect(photos.facets).toEqual([facet]));
  expect(photos.total).toBe(3);
  expect(photos.cursor).toBe("later");
  expect(photos.items).toHaveLength(2);
  rows.mockResolvedValueOnce(response([photo(3), photo(6)], "refresh-tail"));
  await photos.refresh();
  expect(photos.items[0].asset_id).toBe("photo-3");
  counts[2].finish(new Response(JSON.stringify({ detail: "Counts unavailable" }), { status: 503 }));
  await vi.waitFor(() => expect(photos.facetsError).toBe("Counts unavailable"));
  expect(photos.error).toBe("");
  rows.mockResolvedValueOnce(response([photo(4)], "stale-tail"));
  await photos.loadMore();
  expect(photos.items).toHaveLength(3);
  const retry = photos.retryFacets();
  let finishStale!: (response: Response) => void;
  rows.mockImplementationOnce(() => new Promise((resolve) => (finishStale = resolve)));
  const staleRows = photos.loadMore();
  rows.mockResolvedValueOnce(response([photo(5)]));
  await photos.setQuery({
    ...photos.query,
    text: "Canon",
    sort: { field: "relevance", direction: "desc" },
  });
  expect(rows.mock.calls[4][1].signal.aborted).toBe(true);
  finishStale(response([photo(88)]));
  await staleRows;
  expect(photos.items.map((item) => item.asset_id)).toEqual(["photo-5"]);
  expect(counts[3].signal.aborted).toBe(true);
  counts[3].finish(new Response(JSON.stringify({ facets: [facet] })));
  await retry;
  expect(photos.facets).toEqual([]);
  expect(counts[4].request.facets).toEqual([
    "camera",
    "lens",
    "location",
    "set",
    "rating",
    "flag",
    "label",
  ]);
  expect(counts[4].request.query.text).toBe("Canon");
  expect(counts[4].request.query.sort).toEqual({ field: "capture_time", direction: "desc" });
  expect(counts[4].request.cursor).toBeUndefined();
  const rowRequests = rows.mock.calls.length;
  await photos.loadMore();
  expect(rows).toHaveBeenCalledTimes(rowRequests);
  expect(photos.cursor).toBeUndefined();
  expect(new Photos("other", vi.fn()).query.text).toBe("");
  photos.dispose();
  expect(counts.at(-1)!.signal.aborted).toBe(true);
  counts.at(-1)!.finish(new Response(JSON.stringify({ facets: [facet] })));
  await vi.waitFor(() => expect(photos.items.map((item) => item.asset_id)).toEqual(["photo-5"]));
});

describe("counts overlapping the first page", () => {
  const facetResponse = () => new Response(JSON.stringify({ facets: [facet] }));

  it("sends counts before the first page lands and sends them once", async () => {
    const { rows, counts } = stubDeferredPhotoFetch();
    const photos = new Photos("scope", vi.fn());
    photos.filtersOpen = true;
    const load = photos.loadMore();
    await vi.waitFor(() => expect(counts).toHaveLength(1));
    expect(photos.started).toBe(false);
    counts[0](facetResponse());
    await vi.waitFor(() => expect(photos.facets).toEqual([facet]));
    rows[0](response([photo(1)]));
    await load;
    expect(photos.items).toHaveLength(1);
    expect(photos.facets).toEqual([facet]);
    expect(counts).toHaveLength(1);
    photos.dispose();
  });

  it("lets pending counts finish when the first page fails", async () => {
    const { rowFails, counts, countSignals } = stubDeferredPhotoFetch();
    const photos = new Photos("scope", vi.fn());
    photos.filtersOpen = true;
    const load = photos.loadMore();
    await vi.waitFor(() => expect(counts).toHaveLength(1));
    rowFails[0](new Error("page failed"));
    await load;
    expect(countSignals[0].aborted).toBe(false);
    counts[0](facetResponse());
    await vi.waitFor(() => expect(photos.facets).toEqual([facet]));
    photos.dispose();
  });

  it("leaves pending counts alone when the sort changes", async () => {
    const { rows, counts, countSignals } = stubDeferredPhotoFetch();
    const photos = new Photos("scope", vi.fn());
    photos.filtersOpen = true;
    const first = photos.loadMore();
    await vi.waitFor(() => expect(counts).toHaveLength(1));
    rows[0](response([photo(1)]));
    await first;
    const sorted = photos.setSort({ field: "import_time", direction: "desc" });
    await vi.waitFor(() => expect(rows).toHaveLength(2));
    rows[1](response([photo(2)]));
    await sorted;
    expect(countSignals[0].aborted).toBe(false);
    expect(counts).toHaveLength(1);
    photos.dispose();
  });

  it("does not refetch valid counts when Retry reloads a failed first page", async () => {
    const { rows, rowFails, counts } = stubDeferredPhotoFetch();
    const photos = new Photos("scope", vi.fn());
    photos.filtersOpen = true;
    const load = photos.loadMore();
    await vi.waitFor(() => expect(counts).toHaveLength(1));
    counts[0](facetResponse());
    await vi.waitFor(() => expect(photos.facets).toEqual([facet]));
    rowFails[0](new Error("page failed"));
    await load;
    const retry = photos.retry();
    await vi.waitFor(() => expect(rows).toHaveLength(2));
    rows[1](response([photo(1)]));
    await retry;
    expect(counts).toHaveLength(1);
    photos.dispose();
  });

  it("keeps pending counts when a later page fails", async () => {
    const { rows, rowFails, counts, countSignals } = stubDeferredPhotoFetch();
    const photos = new Photos("scope", vi.fn());
    photos.filtersOpen = true;
    const first = photos.loadMore();
    await vi.waitFor(() => expect(counts).toHaveLength(1));
    rows[0](response([photo(1)], "p2"));
    await first;
    const next = photos.loadMore();
    await vi.waitFor(() => expect(rowFails).toHaveLength(2));
    rowFails[1](new Error("page failed"));
    await next;
    expect(countSignals[0].aborted).toBe(false);
    counts[0](facetResponse());
    await vi.waitFor(() => expect(photos.facets).toEqual([facet]));
    expect(counts).toHaveLength(1);
    photos.dispose();
  });

  it("keeps valid counts when a sort change's page fails", async () => {
    const { rows, rowFails, counts } = stubDeferredPhotoFetch();
    const photos = new Photos("scope", vi.fn());
    photos.filtersOpen = true;
    const first = photos.loadMore();
    await vi.waitFor(() => expect(counts).toHaveLength(1));
    counts[0](facetResponse());
    rows[0](response([photo(1)]));
    await first;
    await vi.waitFor(() => expect(photos.facets).toEqual([facet]));
    const sorted = photos.setSort({ field: "import_time", direction: "desc" });
    await vi.waitFor(() => expect(rows).toHaveLength(2));
    rowFails[1](new Error("page failed"));
    await sorted;
    expect(photos.error).toBe("page failed");
    expect(photos.facets).toEqual([facet]);
    photos.dispose();
  });

  it.each(["counts first", "page first"])(
    "offers a working Retry counts when counts and the first page both fail (%s)",
    async (order) => {
      const { rowFails, counts } = stubDeferredPhotoFetch();
      const photos = new Photos("scope", vi.fn());
      photos.filtersOpen = true;
      const load = photos.loadMore();
      await vi.waitFor(() => expect(counts).toHaveLength(1));
      const failCounts = () =>
        counts[0](new Response(JSON.stringify({ detail: "nope" }), { status: 503 }));
      if (order === "counts first") {
        failCounts();
        await vi.waitFor(() => expect(photos.facetsError).toBeTruthy());
        rowFails[0](new Error("page failed"));
        await load;
      } else {
        rowFails[0](new Error("page failed"));
        await load;
        photos.reloadCounts();
        await vi.waitFor(() => expect(counts).toHaveLength(2));
        counts[1](new Response(JSON.stringify({ detail: "nope" }), { status: 503 }));
        await vi.waitFor(() => expect(photos.facetsError).toBeTruthy());
      }
      expect(photos.error).toBe("page failed");
      expect(photos.facetsRetryable).toBe(true);
      const before = counts.length;
      void photos.retryFacets();
      await vi.waitFor(() => expect(counts).toHaveLength(before + 1));
      photos.dispose();
    },
  );

  it("starts counts when Filters opens while the first page loads", async () => {
    const { rows, counts } = stubDeferredPhotoFetch();
    const photos = new Photos("scope", vi.fn());
    const load = photos.loadMore();
    await vi.waitFor(() => expect(rows).toHaveLength(1));
    expect(counts).toHaveLength(0);
    photos.toggleFilters();
    await vi.waitFor(() => expect(counts).toHaveLength(1));
    rows[0](response([photo(1)]));
    await load;
    expect(counts).toHaveLength(1);
    photos.dispose();
  });

  it("restarts counts a reload aborted before the first page landed", async () => {
    const { rows, counts, countSignals } = stubDeferredPhotoFetch();
    const photos = new Photos("scope", vi.fn());
    photos.filtersOpen = true;
    const load = photos.loadMore();
    await vi.waitFor(() => expect(counts).toHaveLength(1));
    photos.reloadCounts();
    await vi.waitFor(() => expect(counts).toHaveLength(2));
    expect(countSignals[0].aborted).toBe(true);
    counts[1](facetResponse());
    rows[0](response([photo(1)]));
    await load;
    await vi.waitFor(() => expect(photos.facets).toEqual([facet]));
    expect(counts).toHaveLength(2);
    photos.dispose();
  });
});

it.each([
  {
    reason: "time_budget_exceeded",
    message: "Some photo counts couldn't be loaded.",
    retryable: true,
  },
  {
    reason: "member_budget_exceeded",
    message: "Photo counts exceed the query's limits. Narrow your search or filters.",
    retryable: false,
  },
  {
    reason: "byte_budget_exceeded",
    message: "Photo counts exceed the query's limits. Narrow your search or filters.",
    retryable: false,
  },
])("handles unavailable $reason counts", async ({ reason, message, retryable }) => {
  const counts = vi
    .fn()
    .mockResolvedValueOnce(
      new Response(JSON.stringify({ facets: [{ dimension: "camera", available: false, reason }] })),
    )
    .mockResolvedValueOnce(new Response(JSON.stringify({ facets: [facet] })));
  const rows = vi.fn(async () => response([photo(1)]));
  vi.stubGlobal("fetch", (url: string, init: RequestInit) =>
    JSON.parse(init.body as string).page_size === 1 ? counts() : rows(),
  );
  const photos = new Photos("scope", vi.fn());
  photos.filtersOpen = true;
  await photos.loadMore();
  await vi.waitFor(() => expect(photos.facetsError).toBe(message));
  expect(photos.facetsRetryable).toBe(retryable);
  if (retryable) {
    await photos.retryFacets();
    expect(counts).toHaveBeenCalledTimes(2);
    expect(rows).toHaveBeenCalledOnce();
    expect(photos.facetsError).toBe("");
    expect(photos.facets).toEqual([facet]);
  }
  photos.dispose();
});

const facet = {
  dimension: "camera",
  available: true,
  total: 3,
  values: [],
  missing: 3,
  other: 0,
};

it.each([
  { action: "reloadCounts", state: "loaded" },
  { action: "refresh", state: "loaded" },
  { action: "live refresh", state: "loaded" },
  { action: "rating change", state: "partial" },
] as const)(
  "drops $state counts after $action while Filters is closed",
  async ({ action, state }) => {
    let finish!: (value: Response) => void;
    let changed = false;
    const counts = vi
      .fn()
      .mockResolvedValueOnce(
        Response.json({
          facets:
            state === "partial"
              ? [facet, { dimension: "rating", available: false, reason: "member_budget_exceeded" }]
              : [facet],
        }),
      )
      .mockImplementationOnce(() => new Promise<Response>((resolve) => (finish = resolve)));
    vi.stubGlobal("fetch", async (_url: string, init: RequestInit) =>
      JSON.parse(init.body as string).page_size === 1
        ? counts()
        : response(changed ? [photo(2), photo(1)] : [photo(1)]),
    );
    const photos = new Photos("scoped", vi.fn());
    photos.filtersOpen = true;
    await photos.loadMore();
    if (state === "loaded") await vi.waitFor(() => expect(photos.facets).toEqual([facet]));
    else {
      await vi.waitFor(() => expect(photos.facetsError).toBeTruthy());
      expect(photos.facetsRetryable).toBe(false);
    }
    photos.toggleFilters();
    changed = true;
    if (action === "rating change") {
      const before = preparedPhoto(1);
      photos.metadataChanged({
        receipt_id: "rating-edit",
        before: [before],
        after: [{ ...before, values: { ...before.values, rating: 5 } }],
      });
    } else if (action === "live refresh") await photos.refresh(undefined, true);
    else await photos[action]();
    expect(counts).toHaveBeenCalledOnce();
    expect(photos.facetsError).toBe("");
    expect(photos.facetsRetryable).toBe(true);
    photos.toggleFilters();
    expect(counts).toHaveBeenCalledTimes(2);
    expect(photos.facetsLoading).toBe(true);
    expect(photos.facets).toEqual([]);
    finish(Response.json({ facets: [{ ...facet, total: 4, missing: 4 }] }));
    await vi.waitFor(() => expect(photos.facetsLoading).toBe(false));
    expect(photos.facets).toEqual([{ ...facet, total: 4, missing: 4 }]);
    photos.dispose();
  },
);

it.each([
  { live: true, more: true },
  { live: true, more: false },
  { live: false, more: true },
  { live: false, more: false },
])(
  "settles a queued Load more after a newer refresh, live=$live, more=$more",
  async ({ live, more }) => {
    const { rows, fetcher } = stubDeferredPhotoFetch();
    const photos = new Photos("scoped", vi.fn());
    try {
      const loading = photos.loadMore();
      await vi.waitFor(() => expect(rows).toHaveLength(1));
      rows[0]!(response([photo(1)], "old-next"));
      await loading;
      const superseded = photos.refresh(undefined, true);
      await vi.waitFor(() => expect(rows).toHaveLength(2));
      const clicked = photos.loadMore();
      const refreshing = photos.refresh(undefined, live);
      await vi.waitFor(() => expect(rows).toHaveLength(3));
      rows[1]!(response([photo(99)], "stale-next"));
      expect(await superseded).toBe(false);
      rows[2]!(response([photo(2)], more ? "new-next" : undefined));
      expect(await refreshing).toBe(true);
      if (more) {
        await vi.waitFor(() => expect(rows).toHaveLength(4));
        expect(JSON.parse(String(fetcher.mock.calls[3]![1].body)).cursor).toBe("new-next");
        rows[3]!(response([photo(3)]));
      }
      await clicked;
      expect(fetcher).toHaveBeenCalledTimes(more ? 4 : 3);
      expect(photos.items.map((item) => item.asset_id)).toEqual(
        more ? ["photo-2", "photo-3"] : ["photo-2"],
      );
    } finally {
      photos.dispose();
    }
  },
);

it("keeps counts through a live refresh until fresh ones replace them", async () => {
  const { rows, counts } = stubDeferredPhotoFetch();
  const photos = new Photos("scoped", vi.fn());
  photos.filtersOpen = true;
  const loading = photos.loadMore();
  await vi.waitFor(() => expect(rows).toHaveLength(1));
  rows[0]!(response([photo(1)], "next"));
  await loading;
  await vi.waitFor(() => expect(counts).toHaveLength(1));
  counts[0]!(Response.json({ facets: [facet] }));
  await vi.waitFor(() => expect(photos.facets).toEqual([facet]));

  let refreshing = photos.refresh(undefined, true);
  await vi.waitFor(() => expect(rows).toHaveLength(2));
  expect(photos.facets).toEqual([facet]);
  rows[1]!(response([photo(1)], "next"));
  await vi.waitFor(() => expect(counts).toHaveLength(2));
  expect(photos.facetsLoading).toBe(true);
  expect(photos.facets).toEqual([facet]);
  counts[1]!(Response.json({ facets: [facet] }));
  await refreshing;
  expect(photos.facets).toEqual([facet]);

  refreshing = photos.refresh(undefined, true);
  await vi.waitFor(() => expect(rows).toHaveLength(3));
  rows[2]!(response([photo(2), photo(1)], "next"));
  await vi.waitFor(() => expect(counts).toHaveLength(3));
  expect(photos.facets).toEqual([facet]);
  counts[2]!(Response.json({ facets: [{ ...facet, total: 2, missing: 2 }] }));
  await refreshing;
  expect(photos.facets).toEqual([{ ...facet, total: 2, missing: 2 }]);
  expect(photos.items.map((item) => item.asset_id)).toEqual(["photo-2", "photo-1"]);
  photos.dispose();
});

it.each([
  ["library", false],
  ["library", true],
  ["hidden", false],
  ["album", false],
  ["map", false],
] as const)(
  "requests filter counts for Library and Hidden but not album or Map; Year only for Hidden or a saved range: %s, %s",
  async (mode, range) => {
    const fetcher = vi.fn(async (_url: string, _init: RequestInit) =>
      response(mode === "map" ? [mapPhoto(1)] : [photo(1)]),
    );
    vi.stubGlobal("fetch", fetcher);
    const scope =
      mode === "album"
        ? { ...photoQuery, filters: { set_ids: ["00000000-0000-4000-8000-000000000001"] } }
        : photoQuery;
    const photos = new Photos(
      "scoped",
      vi.fn(),
      mode === "hidden",
      {
        ...scope,
        filters: {
          ...scope.filters,
          ...(range ? { capture_after: "2024-01-01", capture_before: "2025-01-01" } : {}),
        },
      },
      { projection: mode === "map" ? "map" : undefined },
    );
    await photos.loadMore();
    await vi.waitFor(() => expect(photos.facetsLoading).toBe(false));
    expect(fetcher).toHaveBeenCalledOnce();
    expect(JSON.parse(String(fetcher.mock.calls[0][1].body)).facets).toEqual([]);
    photos.toggleFilters();
    await vi.waitFor(() => expect(photos.facetsLoading).toBe(false));
    const counted = fetcher.mock.calls.filter(
      ([, init]) => JSON.parse(String(init.body)).facets?.length,
    );
    expect(counted).toHaveLength(mode === "map" || mode === "album" ? 0 : 1);
    if (mode !== "map" && mode !== "album") {
      const facets: string[] = JSON.parse(String(counted[0]![1].body)).facets;
      expect(facets.includes("year")).toBe(mode === "hidden" || range);
    }
    fetcher.mockClear();
    await photos.reloadCounts();
    expect(fetcher).toHaveBeenCalledTimes(mode === "map" || mode === "album" ? 0 : 1);
    photos.dispose();
  },
);

it("preserves selected photos when jumping and showing newer photos", async () => {
  const fetcher = vi.fn(async (_url: string, init: RequestInit) =>
    response(JSON.parse(init.body as string).jump_month ? [photo(2)] : [photo(1)]),
  );
  stubPhotoFetch(fetcher);
  const photos = new Photos("scoped", vi.fn());
  await photos.loadMore();
  photos.check("photo-1", true, false, ["photo-1"]);
  await photos.jumpTo("2024-02", false);
  expect([...photos.selectedIDs]).toEqual(["photo-1"]);
  expect(photos.trashTargets.map((item) => item.asset_id)).toEqual(["photo-1"]);
  photos.check("photo-2", true, false, ["photo-2"]);
  await photos.showNewer("2024-02");
  expect([...photos.selectedIDs]).toEqual(["photo-1", "photo-2"]);
  photos.dispose();
});

it("keeps select all results on a jump and clears it on a sort change", async () => {
  const fetcher = vi.fn(async (_url: string, init: RequestInit) =>
    response(JSON.parse(init.body as string).jump_month ? [photo(2)] : [photo(1)]),
  );
  stubPhotoFetch(fetcher);
  const photos = new Photos("scoped", vi.fn());
  await photos.loadMore();
  await photos.selectAllResults();
  await photos.jumpTo("2024-02", false);
  expect(photos.selectsAll).toBe(true);
  expect([...photos.selectedIDs]).toEqual(["photo-1", "photo-2"]);
  await photos.showNewer("2024-02");
  expect(photos.selectsAll).toBe(true);
  await photos.setSort({ field: "capture_time", direction: "asc" });
  expect(photos.selectsAll).toBe(false);
  expect([...photos.selectedIDs]).toEqual([]);
  photos.dispose();
});

it("restarts at an unloaded month and restores newer photos", async () => {
  const fetcher = vi.fn(async (_url: string, _init: RequestInit) => response([photo(1)]));
  stubPhotoFetch(fetcher);
  const photos = new Photos("scoped", vi.fn());
  await photos.loadMore();
  fetcher.mockClear();
  await photos.jumpTo("2024-02", false);
  expect(fetcher).toHaveBeenCalledTimes(1);
  expect(JSON.parse(fetcher.mock.calls[0]![1].body as string).jump_month).toBe("2024-02");
  expect(photos.from).toBe("2024-02");
  fetcher.mockClear();
  await photos.jumpTo("2024-01", true);
  expect(fetcher).not.toHaveBeenCalled();
  await photos.showNewer("2024-01");
  expect(JSON.parse(fetcher.mock.calls[0]![1].body as string).jump_month).toBeUndefined();
  expect(photos.seek).toBe("2024-01");
  photos.dispose();
});

it.each(["months", "sessions"] as const)(
  "sends %s grouping when jumping and refreshing",
  async (grouping) => {
    const fetcher = vi.fn(async (_url: string, _init: RequestInit) => response([photo(2)]));
    stubPhotoFetch(fetcher);
    const photos = new Photos("scoped", vi.fn());
    photos.grouping = grouping;
    await photos.jumpTo("2024-02", false);
    await photos.refresh();
    for (const call of fetcher.mock.calls) {
      const body = JSON.parse(call[1].body as string);
      expect(body.jump_grouping).toBe(grouping);
      expect(body.jump_month).toBe("2024-02");
    }
    expect(photos.displayItems.map((item) => item.asset_id)).toEqual(["photo-2"]);
    photos.dispose();
  },
);

it("restarts for a month at the jump boundary", async () => {
  const fetcher = vi.fn(async (_url: string, _init: RequestInit) =>
    response([photo(1, "2025-01-01T00:00:00Z")]),
  );
  stubPhotoFetch(fetcher);
  const photos = new Photos("scoped", vi.fn());
  await photos.loadMore();
  photos.from = "2025-01";
  fetcher.mockClear();
  await photos.jumpTo("2025-01", true);
  expect(fetcher).toHaveBeenCalledTimes(1);
  expect(JSON.parse(fetcher.mock.calls[0]![1].body as string).jump_month).toBe("2025-01");
  photos.dispose();
});

it("keeps the last timeline jump when the first request is still pending", async () => {
  let finish!: (response: Response) => void;
  const fetcher = vi.fn((_url: string, init: RequestInit) => {
    const month = JSON.parse(init.body as string).jump_month;
    if (month === "2024-02") return new Promise<Response>((resolve) => (finish = resolve));
    return Promise.resolve(response([photo(2)]));
  });
  stubPhotoFetch(fetcher);
  const photos = new Photos("scoped", vi.fn());
  const first = photos.jumpTo("2024-02", false);
  await photos.jumpTo("2023-12", false);
  finish(response([photo(1)]));
  await first;
  expect(photos.from).toBe("2023-12");
  expect(photos.items.map((item) => item.asset_id)).toEqual(["photo-2"]);
  photos.dispose();
});

it("seeks locally in the shown photos after a month jump fails", async () => {
  const fetcher = vi.fn(async (_url: string, init: RequestInit) =>
    JSON.parse(init.body as string).jump_month
      ? Response.json({ code: "down" }, { status: 500 })
      : response([photo(1)]),
  );
  stubPhotoFetch(fetcher);
  const photos = new Photos("scoped", vi.fn());
  await photos.loadMore();
  photos.from = "2024-06";
  await photos.jumpTo("2024-02", false);
  expect(photos.displayItems.map((item) => item.asset_id)).toEqual(["photo-1"]);
  fetcher.mockClear();
  photos.jumpTo("2024-05", true);
  expect(fetcher).not.toHaveBeenCalled();
  expect(photos.seek).toBe("2024-05");
  photos.dispose();
});

it("keeps the latest choice when a held month is chosen while a jump loads", async () => {
  let finish!: (response: Response) => void;
  const fetcher = vi.fn((_url: string, init: RequestInit) => {
    if (JSON.parse(init.body as string).jump_month)
      return new Promise<Response>((resolve) => (finish = resolve));
    return Promise.resolve(response([photo(1)]));
  });
  stubPhotoFetch(fetcher);
  const photos = new Photos("scoped", vi.fn());
  await photos.loadMore();
  photos.from = "2024-06";
  const pending = photos.jumpTo("2023-12", false);
  photos.jumpTo("2024-05", true);
  finish(response([photo(2)]));
  await pending;
  expect(photos.items.map((item) => item.asset_id)).toEqual(["photo-1"]);
  expect(photos.from).toBe("2024-06");
  expect(photos.seek).toBe("2024-05");
  photos.dispose();
});

it("re-requests the jump boundary when the grouping changes", async () => {
  const fetcher = vi.fn(async (_url: string, _init: RequestInit) => response([photo(1)]));
  stubPhotoFetch(fetcher);
  const photos = new Photos("scoped", vi.fn());
  await photos.loadMore();
  fetcher.mockClear();
  await photos.setGrouping("sessions");
  expect(fetcher).not.toHaveBeenCalled();
  expect(photos.grouping).toBe("sessions");
  await photos.jumpTo("2024-02", false);
  fetcher.mockClear();
  await photos.setGrouping("months");
  expect(fetcher).toHaveBeenCalledTimes(1);
  const body = JSON.parse(fetcher.mock.calls[0]![1].body as string);
  expect(body.jump_month).toBe("2024-02");
  expect(photos.from).toBe("2024-02");
  photos.dispose();
});

it("keeps the loaded position and selection when regrouping a jumped view", async () => {
  const fetcher = vi.fn(async (_url: string, init: RequestInit) => {
    const body = JSON.parse(init.body as string);
    return body.cursor ? response([photo(2)]) : response([photo(1)], "next");
  });
  stubPhotoFetch(fetcher);
  const photos = new Photos("scoped", vi.fn());
  await photos.jumpTo("2024-02", false);
  await photos.loadMore();
  photos.check("photo-2", true, false, ["photo-1", "photo-2"]);
  const restore = vi.fn(async () => {});
  const preserve = vi.fn(() => restore);
  fetcher.mockClear();
  await photos.setGrouping("sessions", preserve);
  expect(photos.items.map((item) => item.asset_id)).toEqual(["photo-1", "photo-2"]);
  expect([...photos.selectedIDs]).toEqual(["photo-2"]);
  expect(JSON.parse(fetcher.mock.calls[0]![1].body as string).jump_grouping).toBe("sessions");
  expect(restore).toHaveBeenCalled();
  photos.dispose();
});

it("keeps the old grouping when regrouping is refused or fails", async () => {
  let fail = false;
  const fetcher = vi.fn(async () =>
    fail ? Response.json({ detail: "Offline" }, { status: 500 }) : response([photo(1)]),
  );
  stubPhotoFetch(fetcher);
  const photos = new Photos("scoped", vi.fn());
  await photos.jumpTo("2024-02", false);
  photos.select("photo-1", new MouseEvent("click"), ["photo-1"]);
  photos.authored.stage({ caption: "Unapplied" });
  await photos.setGrouping("sessions");
  expect(photos.grouping).toBe("months");
  photos.authored.reset();
  fail = true;
  await photos.setGrouping("sessions");
  expect(photos.grouping).toBe("months");
  expect(photos.displayItems.map((item) => item.asset_id)).toEqual(["photo-1"]);
  photos.dispose();
});

it("preserves position when grouping an unjumped view", async () => {
  const photos = new Photos("scoped", vi.fn());
  const restore = vi.fn(async () => {});
  await photos.setGrouping("sessions", () => restore);
  expect(photos.grouping).toBe("sessions");
  expect(restore).toHaveBeenCalled();
  photos.dispose();
});

it("keeps the old grouping until the regrouped rows arrive", async () => {
  let finish!: (response: Response) => void;
  let hold = false;
  stubPhotoFetch((_url, init) => {
    if (hold && JSON.parse(init.body as string).jump_month)
      return new Promise<Response>((resolve) => (finish = resolve));
    return Promise.resolve(response([photo(1)]));
  });
  const photos = new Photos("scoped", vi.fn());
  await photos.jumpTo("2024-02", false);
  hold = true;
  const pending = photos.setGrouping("sessions");
  expect(photos.grouping).toBe("months");
  finish(response([photo(1)]));
  await pending;
  expect(photos.grouping).toBe("sessions");
  photos.dispose();
});

it("keeps a grouping change when a live refresh interrupts it", async () => {
  const finishes: Array<(response: Response) => void> = [];
  let hold = false;
  stubPhotoFetch((_url, init) => {
    if (hold && JSON.parse(init.body as string).jump_month)
      return new Promise<Response>((resolve) => finishes.push(resolve));
    return Promise.resolve(response([photo(1)]));
  });
  const photos = new Photos("scoped", vi.fn());
  await photos.jumpTo("2024-02", false);
  hold = true;
  const regroup = photos.setGrouping("sessions");
  const live = photos.refresh(undefined, true);
  finishes[0]!(response([photo(1)]));
  await regroup;
  finishes[1]!(response([photo(1)]));
  await live;
  expect(photos.grouping).toBe("sessions");
  photos.dispose();
});

it("retains the loaded tail when a session boundary adds newer rows", async () => {
  stubPhotoFetch(async (_url, init) => {
    const body = JSON.parse(init.body as string);
    if (body.query.filters.asset_ids || body.cursor) return response([photo(2)]);
    return response(body.jump_grouping === "sessions" ? [photo(3), photo(1)] : [photo(1)], "next");
  });
  const photos = new Photos("scoped", vi.fn());
  await photos.jumpTo("2024-02", false);
  await photos.loadMore();
  await photos.setGrouping("sessions");
  expect(photos.items.map((item) => item.asset_id)).toEqual(["photo-3", "photo-1", "photo-2"]);
  photos.dispose();
});

it("continues regrouping to a matching tail beyond one extra page", async () => {
  const fetcher = vi.fn(async (_url: string, init: RequestInit) => {
    const body = JSON.parse(init.body as string);
    if (body.query.filters.asset_ids) return response([photo(2)]);
    if (body.cursor === "extra") return response([photo(2)]);
    if (body.cursor)
      return response(
        Array.from({ length: 250 }, (_, i) => photo(i + 10)),
        "extra",
      );
    return response(body.jump_grouping === "sessions" ? [photo(1), photo(4)] : [photo(1)], "next");
  });
  stubPhotoFetch(fetcher);
  const photos = new Photos("scoped", vi.fn());
  await photos.jumpTo("2024-02", false);
  photos.items = [photo(1), photo(2)];
  photos.cursor = "next";
  await photos.setGrouping("sessions");
  expect(photos.items.at(-1)?.asset_id).toBe("photo-2");
  photos.dispose();
});

it("does not scan beyond the loaded count when the old tail left the query", async () => {
  const fetcher = vi.fn(async (_url: string, init: RequestInit) => {
    const body = JSON.parse(init.body as string);
    if (body.query.filters.asset_ids) return response([]);
    if (body.cursor) return response([photo(3)]);
    return response([photo(1)], "next");
  });
  stubPhotoFetch(fetcher);
  const photos = new Photos("scoped", vi.fn());
  await photos.jumpTo("2024-02", false);
  photos.items = [photo(2)];
  fetcher.mockClear();
  await photos.setGrouping("sessions");
  expect(fetcher.mock.calls.some(([, init]) => JSON.parse(init.body as string).cursor)).toBe(false);
  photos.dispose();
});

it("does not scan older pages when the old tail moved newer than the jump", async () => {
  const fetcher = vi.fn(async (_url: string, init: RequestInit) => {
    const body = JSON.parse(init.body as string);
    if (body.query.filters.asset_ids) return response([photo(2, "2026-06-01T12:00:00")]);
    if (body.cursor) return response([photo(3, "2023-01-01T12:00:00")]);
    return response([photo(1, "2024-02-01T12:00:00")], "next");
  });
  stubPhotoFetch(fetcher);
  const photos = new Photos("scoped", vi.fn());
  await photos.jumpTo("2024-02", false);
  photos.items = [photo(2, "2023-01-01T12:00:00")];
  fetcher.mockClear();
  await photos.setGrouping("sessions");
  expect(fetcher.mock.calls.some(([, init]) => JSON.parse(init.body as string).cursor)).toBe(false);
  photos.dispose();
});

it("keeps a tail that sorts after the first row across capture time offsets", async () => {
  const first = {
    ...photo(1, "2024-02-01T10:00:00-05:00"),
    capture_time_timezone: "offset" as const,
    capture_time_offset: "-05:00",
  };
  const tail = {
    ...photo(2, "2024-02-01T11:00:00+02:00"),
    capture_time_timezone: "offset" as const,
    capture_time_offset: "+02:00",
  };
  stubPhotoFetch(async (_url, init) => {
    const body = JSON.parse(init.body as string);
    if (body.query.filters.asset_ids || body.cursor) return response([tail]);
    return response([first], "next");
  });
  const photos = new Photos("scoped", vi.fn());
  await photos.jumpTo("2024-02", false);
  photos.items = [tail];
  await photos.setGrouping("sessions");
  expect(photos.items.map((item) => item.asset_id)).toEqual(["photo-1", "photo-2"]);
  photos.dispose();
});

it("keeps a tail with an equal zoneless timestamp at a different fractional precision", async () => {
  const first = {
    ...photo(1, "2024-02-01T10:00:00.1"),
    capture_time_precision: "fraction" as const,
  };
  const tail = {
    ...photo(2, "2024-02-01T10:00:00.10"),
    capture_time_precision: "fraction" as const,
  };
  stubPhotoFetch(async (_url, init) => {
    const body = JSON.parse(init.body as string);
    if (body.query.filters.asset_ids || body.cursor) return response([tail]);
    return response([first], "next");
  });
  const photos = new Photos("scoped", vi.fn());
  await photos.jumpTo("2024-02", false);
  photos.items = [tail];
  await photos.setGrouping("sessions");
  expect(photos.items.map((item) => item.asset_id)).toEqual(["photo-1", "photo-2"]);
  photos.dispose();
});

it("stops a live regroup once it has the previously loaded tail", async () => {
  let finish!: (response: Response) => void;
  let hold = false;
  const fetcher = vi.fn((_url: string, init: RequestInit) => {
    const body = JSON.parse(init.body as string);
    if (hold && !finish && body.jump_month)
      return new Promise<Response>((resolve) => (finish = resolve));
    return Promise.resolve(body.cursor ? response([photo(2)]) : response([photo(1)], "next"));
  });
  stubPhotoFetch(fetcher);
  const photos = new Photos("scoped", vi.fn());
  await photos.jumpTo("2024-02", false);
  hold = true;
  fetcher.mockClear();
  const regroup = photos.setGrouping("sessions");
  const live = photos.refresh(undefined, true);
  finish(response([photo(1)], "next"));
  await Promise.all([regroup, live]);
  expect(
    fetcher.mock.calls.filter(([, init]) => JSON.parse(init.body as string).cursor),
  ).toHaveLength(0);
  photos.dispose();
});

it("restores grouping when a pending jump is regrouped and cancelled", async () => {
  let finish!: (response: Response) => void;
  stubPhotoFetch((_url, init) =>
    JSON.parse(init.body as string).jump_month
      ? new Promise<Response>((resolve) => (finish = resolve))
      : Promise.resolve(response([photo(1)])),
  );
  const photos = new Photos("scoped", vi.fn());
  await photos.loadMore();
  void photos.jumpTo("2024-02", false);
  void photos.setGrouping("sessions");
  photos.cancelJump();
  finish(response([photo(2)]));
  expect(photos.grouping).toBe("months");
  photos.dispose();
});

it("restores the previous photos when a pending timeline jump is cancelled", async () => {
  let finish!: (response: Response) => void;
  const fetcher = vi.fn((_url: string, init: RequestInit) => {
    if (JSON.parse(init.body as string).jump_month)
      return new Promise<Response>((resolve) => (finish = resolve));
    return Promise.resolve(response([photo(1)]));
  });
  stubPhotoFetch(fetcher);
  const photos = new Photos("scoped", vi.fn());
  await photos.loadMore();
  photos.check("photo-1", true, false, ["photo-1"]);
  const pending = photos.jumpTo("2024-02", false);
  expect(photos.displayItems.map((item) => item.asset_id)).toEqual(["photo-1"]);
  photos.cancelJump();
  finish(response([photo(2)]));
  await pending;
  expect(photos.items.map((item) => item.asset_id)).toEqual(["photo-1"]);
  expect([...photos.selectedIDs]).toEqual(["photo-1"]);
  expect(photos.from).toBe("");
  expect(photos.seek).toBe("");
  expect(photos.error).toBe("");
  photos.dispose();

  const failedFetch = vi.fn(async (_url: string, init: RequestInit) =>
    JSON.parse(init.body as string).jump_month
      ? response([photo(2)])
      : Response.json({ code: "down" }, { status: 500 }),
  );
  stubPhotoFetch(failedFetch);
  const jumped = new Photos("scoped", vi.fn());
  await jumped.jumpTo("2024-02", false);
  jumped.check("photo-2", true, false, ["photo-2"]);
  await jumped.showNewer("2024-02");
  jumped.cancelJump();
  expect(jumped.items.map((item) => item.asset_id)).toEqual(["photo-2"]);
  expect([...jumped.selectedIDs]).toEqual(["photo-2"]);
  expect(jumped.from).toBe("2024-02");
  expect(jumped.error).toBe("");
  jumped.dispose();
});

it("uses displayed rows for stack actions and hiding after a jump fails", async () => {
  const stack = { asset_ids: ["photo-1", "photo-2"], representative_id: "photo-1" };
  const fetcher = vi.fn(async (url: string, init: RequestInit) => {
    if (url.endsWith("/hide")) return Response.json({ detail: "Refused" }, { status: 412 });
    if (JSON.parse(init.body as string).jump_month)
      return Response.json({ detail: "Offline" }, { status: 500 });
    return response([{ ...photo(1), stack }, { ...photo(2), stack }, photo(3)]);
  });
  stubPhotoFetch(fetcher);
  const photos = new Photos("scoped", vi.fn());
  photos.items = [{ ...photo(1), stack }, { ...photo(2), stack }, photo(3)];
  photos.started = true;
  await photos.jumpTo("2024-02", false);
  expect(photos.stackMembers("photo-1")).toEqual(["photo-1", "photo-2"]);
  photos.toggleStack("photo-1");
  expect(photos.expandedStacks.has("photo-1")).toBe(true);
  photos.toggleStack("photo-1");
  photos.check("photo-1", true, false, ["photo-1", "photo-2", "photo-3"]);
  expect([...photos.selectedIDs]).toEqual(["photo-1", "photo-2"]);
  await photos.setHidden("photo-3");
  expect(fetcher.mock.calls.some(([url]) => url.endsWith("/photo-3/hide"))).toBe(true);
  expect(photos.actionError).toContain("Refused");
  await photos.retry();
  expect(JSON.parse(fetcher.mock.calls.at(-1)![1].body as string).jump_month).toBe("2024-02");
  photos.dispose();
});

it("removes a hidden photo from the displayed rows when the refresh fails", async () => {
  const fetcher = vi.fn(async (url: string) =>
    url.endsWith("/hide")
      ? Response.json({ id: "photo-1", revision: 2 })
      : Response.json({ detail: "Offline" }, { status: 500 }),
  );
  stubPhotoFetch(fetcher);
  const photos = new Photos("scoped", vi.fn());
  photos.items = [photo(1), photo(2)];
  photos.total = 2;
  photos.started = true;
  photos.check("photo-1", true, false, ["photo-1", "photo-2"]);
  await photos.jumpTo("2024-02", false);
  await photos.setHidden("photo-1");
  expect(photos.displayItems.map((item) => item.asset_id)).toEqual(["photo-2"]);
  photos.cancelJump();
  expect(photos.total).toBe(1);
  expect([...photos.selectedIDs]).toEqual([]);
  photos.dispose();
});

it("keeps the jumped photos when showing newer photos fails", async () => {
  const fetcher = vi.fn(async (_url: string, init: RequestInit) =>
    JSON.parse(init.body as string).jump_month
      ? response([photo(2)])
      : Response.json({ code: "down" }, { status: 500 }),
  );
  stubPhotoFetch(fetcher);
  const photos = new Photos("scoped", vi.fn());
  await photos.jumpTo("2024-02", false);
  photos.check("photo-2", true, false, ["photo-2"]);
  await photos.showNewer("2024-02");
  expect(photos.error).not.toBe("");
  expect(photos.displayItems.map((item) => item.asset_id)).toEqual(["photo-2"]);
  photos.dispose();
});

it("retries an expired cursor from the jumped month and looks up newer photos", async () => {
  const fetcher = vi
    .fn()
    .mockResolvedValueOnce(response([photo(1)], "expired"))
    .mockResolvedValueOnce(Response.json({ code: "cursor_expired" }, { status: 422 }))
    .mockResolvedValueOnce(response([photo(1)]))
    .mockResolvedValueOnce(response([photo(2)]));
  stubPhotoFetch(fetcher);
  const photos = new Photos("scoped", vi.fn());
  await photos.jumpTo("2024-02", false);
  await photos.loadMore();
  await photos.retry();
  expect(JSON.parse(fetcher.mock.calls[2]![1].body as string).jump_month).toBe("2024-02");
  const item = await photos.reload("photo-2", new AbortController().signal);
  expect(item.asset_id).toBe("photo-2");
  expect(JSON.parse(fetcher.mock.calls[3]![1].body as string).jump_month).toBeUndefined();
  photos.dispose();
});

it("refuses an unloaded timeline jump while edits are unsaved", async () => {
  const fetcher = vi.fn(async () => response([photo(1)]));
  stubPhotoFetch(fetcher);
  const photos = new Photos("scoped", vi.fn());
  await photos.loadMore();
  photos.select("photo-1", new MouseEvent("click"), ["photo-1"]);
  photos.authored.stage({ caption: "Unapplied" });
  fetcher.mockClear();
  expect(photos.jumpTo("2024-02", false)).toBe(false);
  expect(photos.authored.notice).toBe("Apply or clear your metadata edits before changing photos.");
  await photos.showNewer("2024-02");
  expect(photos.seek).toBe("");
  expect(photos.from).toBe("");
  expect([...photos.selectedIDs]).toEqual(["photo-1"]);
  expect(fetcher).not.toHaveBeenCalled();
  photos.dispose();
});

it("allows date navigation only in Captured newest order while idle", () => {
  const photos = new Photos("scoped", vi.fn());
  expect(photos.canJump).toBe(true);
  photos.query = { ...photos.query, sort: { field: "capture_time", direction: "asc" } };
  expect(photos.canJump).toBe(false);
  photos.query = { ...photos.query, sort: { field: "import_time", direction: "desc" } };
  expect(photos.canJump).toBe(false);
  photos.query = { ...photos.query, sort: { field: "capture_time", direction: "desc" } };
  photos.hiding = true;
  expect(photos.canJump).toBe(false);
  photos.hiding = false;
  photos.trashing = true;
  expect(photos.canJump).toBe(false);
  photos.dispose();
});

it.each(["hiding", "trashing"] as const)("keeps the sort during %s", async (mutation) => {
  const fetcher = vi.fn(async () => response([photo(1)]));
  stubPhotoFetch(fetcher);
  const photos = new Photos("scoped", vi.fn());
  await photos.loadMore();
  photos.selectLoaded();
  await photos.jumpTo("2024-02", true);
  const query = photos.query;
  fetcher.mockClear();
  photos[mutation] = true;
  await photos.setSort({ field: "import_time", direction: "desc" });
  expect(photos.query).toEqual(query);
  expect(photos.seek).toBe("2024-02");
  expect([...photos.selectedIDs]).toEqual(["photo-1"]);
  expect(fetcher).not.toHaveBeenCalled();
  photos.dispose();
});

it.each(["query", "sort"] as const)(
  "clears a pending jump on a new %s, with query changes also clearing timeline counts",
  async (change) => {
    stubPhotoFetch(async () => response([photo(1)]));
    const photos = new Photos("scoped", vi.fn());
    await photos.loadTimeline();
    await photos.jumpTo("2024-02", true);
    expect(photos.seek).toBe("2024-02");
    vi.spyOn(snapshots, "fetchPhotoTimeline").mockImplementation(() => new Promise(() => {}));
    if (change === "query") void photos.setQuery({ ...photos.query, text: "river" });
    else await photos.setSort({ field: "added_time", direction: "desc" });
    expect(photos.seek).toBe("");
    if (change === "query") expect(photos.timeline).toBeUndefined();
    photos.dispose();
  },
);

describe("frozen photo runs", () => {
  let photos: Photos;
  let fetcher: ReturnType<typeof vi.fn<() => Promise<Response>>>;
  let result: Parameters<Photos["setFrozen"]>[0];
  beforeEach(() => {
    vi.useFakeTimers();
    fetcher = vi.fn(async () => response([]));
    stubPhotoFetch(fetcher);
    photos = new Photos("session", vi.fn());
    result = {
      run: { expires_at: new Date(Date.now() + 1000).toISOString() },
      snapshot: { snapshot_id: "frozen" },
    } as Parameters<Photos["setFrozen"]>[0];
    photos.setFrozen(result);
  });
  afterEach(() => photos.dispose());

  it("clears frozen results after a query change completes", async () => {
    await photos.setQuery({ ...photoQuery, text: "river" });
    expect(photos.frozen).toBeUndefined();
  });

  it("clears frozen results when the saved revision changes", async () => {
    const payload = photos.savedPhotoQuery;
    photos.smartSet = savedSmartSetFixture(payload, await queryFingerprint(payload), {
      name: "River",
    });
    photos.setFrozen(result);
    photos.smartSet = { ...photos.smartSet, revision: 2 };
    photos.reconcileFrozen();
    expect(photos.frozen).toBeUndefined();
  });

  it("replaces frozen handles and expires only the current result", async () => {
    const replacement = {
      ...result,
      run: { ...result.run, expires_at: new Date(Date.now() + 10_000).toISOString() },
      snapshot: { ...result.snapshot, snapshot_id: "replacement" },
    };
    photos.setFrozen(replacement);
    expect(photos.frozen?.snapshot.snapshot_id).toBe("replacement");
    await vi.advanceTimersByTimeAsync(1000);
    expect(photos.frozen?.snapshot.snapshot_id).toBe("replacement");
    expect(photos.frozenExpired).toBe(false);
    await vi.advanceTimersByTimeAsync(9000);
    expect(photos.frozen).toBeUndefined();
    expect(photos.frozenExpired).toBe(true);
    await photos.setQuery({ ...photoQuery, text: "new query" });
    expect(photos.frozenExpired).toBe(false);
  });
});

it("ignores a broken stored smart-set ID during recovery and refresh", async () => {
  const original = new Photos("session", vi.fn());
  original.rememberSmartSet(await savedSmartSet());
  original.dispose();
  const key = localStorage.key(0)!;
  localStorage.setItem(key, "broken");
  const fetcher = vi.fn();
  vi.stubGlobal("fetch", fetcher);
  const photos = new Photos("session", vi.fn());
  await expect(photos.recoverSmartSet()).resolves.toBeUndefined();
  await expect(photos.recoverSmartSet(true)).resolves.toBeUndefined();
  expect(photos.smartSet).toBeUndefined();
  expect(fetcher).not.toHaveBeenCalled();
  photos.dispose();
});

it("recovers smart sets without stale identities", async () => {
  const saved = await savedSmartSet();
  const original = new Photos("session", vi.fn());
  original.rememberSmartSet(saved);
  original.dispose();
  const fetcher = vi.fn(async () => savedSmartSetResponse(saved));
  vi.stubGlobal("fetch", fetcher);
  const photos = new Photos("session", vi.fn());
  photos.query = saved.payload;
  await photos.recoverSmartSet();
  expect(photos.smartSet?.id).toBe(saved.id);
  const otherSession = new Photos("other-session", vi.fn());
  await otherSession.recoverSmartSet();
  expect(otherSession.smartSet).toBeUndefined();
  expect(fetcher).toHaveBeenCalledOnce();
  otherSession.dispose();
  photos.dispose();

  localStorage.clear();
  const mismatched = new Photos("session", vi.fn());
  mismatched.rememberSmartSet(saved);
  mismatched.smartSet = undefined;
  await mismatched.recoverSmartSet();
  expect(mismatched.smartSet).toBeUndefined();
  expect(localStorage.length).toBe(0);
  mismatched.dispose();

  localStorage.clear();
  const old = await savedSmartSet(1),
    current = await savedSmartSet(2),
    newest = await savedSmartSet(3);
  let finishOld!: (response: Response) => void;
  const overlappingFetch = vi
    .fn()
    .mockImplementationOnce(() => new Promise<Response>((resolve) => (finishOld = resolve)))
    .mockResolvedValueOnce(savedSmartSetResponse(current));
  stubPhotoFetch(overlappingFetch);
  const overlapping = new Photos("session", vi.fn());
  overlapping.rememberSmartSet(old);
  const first = overlapping.recoverSmartSet();
  await overlapping.recoverSmartSet();
  expect(overlapping.smartSet?.revision).toBe(2);
  finishOld(savedSmartSetResponse(old));
  await first;
  expect(overlapping.smartSet?.revision).toBe(2);
  overlapping.rememberSmartSet(newest);
  overlappingFetch.mockResolvedValueOnce(savedSmartSetResponse(current));
  await overlapping.recoverSmartSet();
  expect(overlapping.smartSet?.revision).toBe(3);
  overlapping.dispose();

  localStorage.clear();
  const opened = await savedSmartSet(2, "00000000-0000-4000-8000-000000000002");
  let finishPending!: (response: Response) => void;
  const selectionFetch = vi.fn((url: string) =>
    url.endsWith("/photos/assets/query")
      ? Promise.resolve(response([]))
      : new Promise<Response>((resolve) => (finishPending = resolve)),
  );
  stubPhotoFetch(selectionFetch);
  const selection = new Photos("session", vi.fn());
  selection.rememberSmartSet(old);
  const pending = selection.recoverSmartSet();
  await selection.openSmartSet(opened);
  finishPending(savedSmartSetResponse(old));
  await pending;
  expect(selection.smartSet?.id).toBe(opened.id);
  selection.dispose();

  localStorage.clear();
  const prior = new Photos("session", vi.fn());
  prior.rememberSmartSet(old);
  prior.smartSet = undefined;
  prior.dispose();
  let finishDeleted!: (response: Response) => void;
  const deletionFetch = vi
    .fn()
    .mockImplementationOnce(() => new Promise<Response>((resolve) => (finishDeleted = resolve)))
    .mockResolvedValueOnce(Response.json({ detail: "gone", code: "not_found" }, { status: 404 }));
  stubPhotoFetch(deletionFetch);
  const deleted = new Photos("session", vi.fn());
  const recovery = deleted.recoverSmartSet();
  await deleted.recoverSmartSet();
  expect(deleted.smartSet).toBeUndefined();
  finishDeleted(savedSmartSetResponse(old));
  await recovery;
  expect(deleted.smartSet).toBeUndefined();
  expect(localStorage.length).toBe(0);
  deleted.dispose();
});

it("remembers a smart set before its first search fails", async () => {
  const saved = await savedSmartSet();
  const fetcher = vi
    .fn()
    .mockResolvedValue(Response.json({ detail: "Unavailable" }, { status: 503 }));
  stubPhotoFetch(fetcher);
  const photos = new Photos("session", vi.fn());
  expect(photos.openSmartSet(saved)).toBe(true);
  expect(photos.smartSet?.id).toBe(saved.id);
  expect(localStorage.length).toBe(1);
  expect(fetcher).toHaveBeenCalledOnce();
  expect(JSON.parse(fetcher.mock.calls[0][1].body).query).toMatchObject({
    text: "rating:5",
    syntax: "advanced",
    filters: { kinds: ["photo", "video"] },
  });
  await waitFor(() => expect(photos.error).toBe("Unavailable"));
  photos.dispose();
});

it.each([
  { status: 401, code: "unauthorized", hidden: false },
  { status: 403, code: "hidden_locked", hidden: true },
])("retains search error state after access failure: $code", async ({ status, code, hidden }) => {
  stubPhotoFetch(
    vi.fn().mockResolvedValue(Response.json({ detail: "Access denied", code }, { status })),
  );
  const onauth = vi.fn();
  const photos = new Photos("session", onauth, hidden);
  expect(await photos.loadMore()).toBeUndefined();
  expect(onauth).toHaveBeenCalledOnce();
  expect(photos.error).toBe("Access denied");
  expect(photos.loading).toBe(false);
  photos.dispose();
});

it.each(["hiding", "trashing"] as const)(
  "rejects smart-set opening during %s",
  async (mutation) => {
    const saved = await savedSmartSet();
    const fetcher = vi.fn().mockResolvedValue(response([]));
    stubPhotoFetch(fetcher);
    const photos = new Photos("session", vi.fn());
    photos[mutation] = true;
    expect(await photos.openSmartSet(saved)).toBe(false);
    expect(photos.smartSet).toBeUndefined();
    expect(fetcher).not.toHaveBeenCalled();
    photos[mutation] = false;
    expect(await photos.openSmartSet(saved)).toBe(true);
    expect(photos.smartSet?.id).toBe(saved.id);
    expect(JSON.parse(fetcher.mock.calls[0][1].body).query).toMatchObject({
      text: "rating:5",
      syntax: "advanced",
      filters: { kinds: ["photo", "video"] },
    });
    photos.dispose();
  },
);

it("saves photo ordering as a Documents-compatible search", () => {
  for (const field of ["capture_time", "relevance"] as const) {
    const photos = new Photos("session", vi.fn());
    photos.query = {
      ...photoQuery,
      text: "rating:5 pick label:red",
      syntax: "advanced",
      sort: { field, direction: "desc" },
    };
    expect(photos.savedPhotoQuery.sort).toEqual({ field: "name", direction: "asc" });
    expect(photos.savedPhotoQuery.filters.kinds).toEqual(["photo", "video"]);
    expect(photos.savedPhotoQuery).toMatchObject({
      syntax: "advanced",
      text: "rating:5 pick label:red",
    });
    expect(photos.query.sort.field).toBe(field);
    photos.dispose();
  }
});

it("ignores relevance sorting while unavailable", () => {
  const photos = new Photos("session", vi.fn());
  photos.setSort({ field: "relevance", direction: "desc" });
  expect(photos.query.sort.field).toBe("capture_time");
  photos.dispose();
});

it.each([
  ...(["check", "clear", "query"] as const).map((action) => ["clean", action] as const),
  ...(
    [
      "select",
      "check",
      "clear",
      "loaded",
      "all",
      "query",
      "sort",
      "hide",
      "trash",
      "rejects",
    ] as const
  ).map((action) => ["dirty", action] as const),
])(
  "preserves dirty scopes and releases clean prepared sessions, draft=%s, action=%s",
  async (state, action) => {
    const fetcher = vi.fn().mockResolvedValue(Response.json({ items: [], total: 0 }));
    vi.stubGlobal("fetch", fetcher);
    const photos = new Photos("scoped", vi.fn());
    photos.items = [photo(1), photo(2)];
    photos.started = true;
    if (state === "clean") {
      photos.selectAllResults();
      photos.authored.targets = [1, 2, 3].map((id) =>
        preparedPhoto(id, { asset_revision: 7, revision: 2, node_revision: 2 }),
      );
      expect([...photos.selectedIDs]).toEqual(["photo-1", "photo-2", "photo-3"]);
    } else {
      photos.select("photo-1", new MouseEvent("click"), ["photo-1", "photo-2"]);
      if (action === "rejects") {
        photos.authored.targets = [preparedPhoto(1)];
        photos.rejects = rejectsPreview();
      }
      photos.authored.stage({ caption: "Unapplied" });
    }
    const revision = photos.editScopeRevision;
    const transitions: Record<string, () => unknown> = {
      select: () => photos.select("photo-2", new MouseEvent("click"), ["photo-1", "photo-2"]),
      check: () =>
        state === "clean"
          ? photos.check("photo-1", false, false, ["photo-1", "photo-2"])
          : photos.check("photo-2", true, false, ["photo-1", "photo-2"]),
      clear: () => photos.clearSelection(),
      loaded: () => photos.selectLoaded(),
      all: () => photos.selectAllResults(),
      query: () =>
        photos.setQuery({
          ...photoQuery,
          text: state === "clean" ? "another search" : "New search",
        }),
      sort: () => photos.setSort({ field: "import_time", direction: "desc" }),
      hide: () => photos.setHidden("photo-1"),
      trash: () => photos.trashSelected(),
      rejects: async () => {
        await photos.previewRejects();
        return photos.trashRejects();
      },
    };
    const result = await transitions[action]!();
    if (state === "clean") {
      expect(photos.authored.targets).toHaveLength(0);
      if (action === "check") {
        expect(photos.allResults).toBe(false);
        expect([...photos.selectedIDs]).toEqual(["photo-2", "photo-3"]);
      }
    } else {
      if (action === "rejects") {
        expect(result).toBe(false);
        expect(photos.authored.targets.map((target) => target.asset_id)).toEqual(["photo-1"]);
      }
      expect(fetcher).not.toHaveBeenCalled();
      expect([...photos.selectedIDs]).toEqual(["photo-1"]);
      expect(photos.editScopeRevision).toBe(revision);
      expect(photos.query).toEqual(photoQuery);
      expect(photos.authored.patch).toEqual({ caption: "Unapplied" });
      photos.authored.clearDraft();
      photos.selectLoaded();
      expect([...photos.selectedIDs]).toEqual(["photo-1", "photo-2"]);
    }
    photos.dispose();
  },
);

it("patches display-file rotation and representative revisions", () => {
  const photos = new Photos(
    "scoped",
    vi.fn(),
    false,
    { ...photoQuery, mode: "semantic", text: "sunset" },
    { projection: "map" },
  );
  photos.items = [mapPhoto(1), mapPhoto(2)];
  photos.snapshotID = "ranked-map";
  const before = preparedPhoto(1),
    after = { ...before, revision: 2, values: { ...before.values, rotation: 90 as const } };
  expect(
    photos.metadataChanged({ receipt_id: "rotated", before: [before], after: [after] }),
  ).toEqual(new Map([[before.file_id, 90]]));
  expect(photos.items.map((row) => row.rotation)).toEqual([90, 0]);
  const companion = { ...before, file_id: "raw-1" };
  photos.metadataChanged({
    receipt_id: "companion",
    before: [companion],
    after: [{ ...companion, values: { ...companion.values, rotation: 180 } }],
  });
  expect(photos.items[0]!.rotation).toBe(90);
  expect(photos.snapshotID).toBe("ranked-map");
  photos.metadataChanged({
    receipt_id: "representative-undo",
    before: [before],
    after: [after],
    representatives: [
      { asset_id: "photo-1", before_revision: 3, after_revision: 4, before: 1, after: 2 },
    ],
  });
  expect(photos.items.map((row) => row.revision)).toEqual([4, mapPhoto(2).revision]);
  expect(photos.items.map((row) => row.rotation)).toEqual([90, 0]);
  expect(photos.items.map((row) => row.asset_id)).toEqual(["photo-1", "photo-2"]);
  expect(photos.snapshotID).toBe("ranked-map");
  photos.dispose();
});

it.each([
  [{}, "", false],
  [{}, "harbor", true],
  [{}, "  ", false],
  [{ set_ids: ["album"] }, "", false],
  [{ gps_bounds: { south: "0", west: "0", north: "1", east: "1" } }, "", false],
  [{ capture_after: "2024-01-01" }, "", false],
  [{ rating_min: 3 }, "", true],
  [{ rating_max: 0 }, "", true],
  [{ flags: ["pick"] }, "", true],
  [{ flags: [] }, "", false],
  [{ labels: ["red"] }, "", true],
  [{ tag_ids: ["tag"] }, "", true],
  [{ exclude_tag_ids: ["tag"] }, "", true],
  [{ no_tags: true }, "", true],
  [{ no_tags: false }, "", false],
  [{ modified_after: "2024-01-01" }, "", true],
  [{ modified_before: "2024-01-01" }, "", true],
] as const)(
  "decides whether filters %j and text %j depend on edited metadata",
  (filters, text, expected) => {
    const photos = new Photos("scoped", vi.fn(), false, {
      ...photoQuery,
      text,
      filters: filters as Query["filters"],
    });
    expect(photos.dependsOnAuthored).toBe(expected);
    photos.dispose();
  },
);

it.each(["listed", "outside", "recount failure"] as const)(
  "keeps the Map count accurate after trashing a prepared target, %s",
  async (scenario) => {
    const photos = new Photos("scoped", vi.fn(), false, photoQuery, { projection: "map" });
    photos.items = scenario === "listed" ? [mapPhoto(1), mapPhoto(2)] : [mapPhoto(2)];
    photos.started = true;
    photos.total = photos.items.length;
    photos.selectAllResults();
    photos.authored.targets = [preparedPhoto(1, { asset_revision: 1 })];
    const fetcher = vi.fn().mockResolvedValueOnce(Response.json({ id: "photo-1", revision: 2 }));
    if (scenario === "outside")
      fetcher.mockResolvedValueOnce(
        Response.json({ items: [], map_items: [mapPhoto(2)], total: 1 }),
      );
    if (scenario === "recount failure")
      fetcher
        .mockResolvedValueOnce(Response.json({ detail: "Busy" }, { status: 503 }))
        .mockResolvedValue(Response.json({ items: [], map_items: [mapPhoto(2)], total: 1 }));
    vi.stubGlobal("fetch", fetcher);
    expect(await photos.trashSelected()).toBe(true);
    await vi.waitFor(() => expect(photos.loading).toBe(false));
    expect(photos.items.map((row) => row.asset_id)).toEqual(["photo-2"]);
    expect(photos.total).toBe(1);
    if (scenario === "listed") expect(fetcher).toHaveBeenCalledOnce();
    else expect(JSON.parse(fetcher.mock.calls[1]![1].body).page_size).toBe(1);
    photos.dispose();
  },
);

it("retries a cancelled Map recount when the Map resumes", async () => {
  const photos = new Photos("scoped", vi.fn(), false, photoQuery, { projection: "map" });
  photos.items = [mapPhoto(2)];
  photos.started = true;
  photos.total = 2;
  photos.selectAllResults();
  photos.authored.targets = [preparedPhoto(1, { asset_revision: 1 })];
  const fetcher = vi
    .fn()
    .mockResolvedValueOnce(Response.json({ id: "photo-1", revision: 2 }))
    .mockImplementationOnce(
      (_url: string, init: RequestInit) =>
        new Promise((_resolve, reject) =>
          init.signal!.addEventListener("abort", () => reject(init.signal!.reason), { once: true }),
        ),
    )
    .mockImplementation(async () =>
      Response.json({ items: [], map_items: [mapPhoto(2)], total: 1 }),
    );
  vi.stubGlobal("fetch", fetcher);
  const trashed = photos.trashSelected();
  await vi.waitFor(() => expect(fetcher).toHaveBeenCalledTimes(2));
  photos.cancelPending();
  await trashed;
  photos.cancelPending();
  expect(photos.total).toBe(2);
  await photos.resume();
  await vi.waitFor(() => expect(photos.total).toBe(1));
  expect(
    fetcher.mock.calls.slice(1).every(([, init]) => JSON.parse(init.body).page_size === 1),
  ).toBe(true);
  photos.dispose();
});

it.each([{ rating: 5 }, { flag: "pick" as const }, { label: "red" as const }])(
  "refreshes authored facet counts after %j edits in an unfiltered view",
  (patch) => {
    const photos = new Photos("scoped", vi.fn());
    const counts = vi.spyOn(photos, "reloadCounts").mockReturnValue(undefined);
    const before = preparedPhoto(1);
    photos.metadataChanged({
      receipt_id: "facet-edit",
      before: [before],
      after: [{ ...before, values: { ...before.values, ...patch } }],
    });
    expect(counts).toHaveBeenCalledOnce();
    photos.dispose();
  },
);

it("looks up large captured sets in at most four concurrent 64-ID queries, preserving input order", async () => {
  const ids = Array.from({ length: 321 }, (_, index) => `photo-${index + 1}`);
  let active = 0,
    peak = 0;
  const sizes: number[] = [];
  const waiting: (() => void)[] = [];
  stubPhotoFetch(async (_url, init) => {
    const request = JSON.parse(String(init.body));
    expect(request.page_size).toBe(250);
    expect(request.hidden).toBe(false);
    const batch: string[] = request.query.filters.asset_ids;
    sizes.push(batch.length);
    peak = Math.max(peak, ++active);
    await new Promise<void>((resolve) => waiting.push(resolve));
    active--;
    return response(
      batch
        .slice()
        .reverse()
        .map((id) => ({ ...photo(1), asset_id: id })),
    );
  });
  const result = lookupPhotoRows("session", ids);
  await waitFor(() => expect(waiting).toHaveLength(4));
  waiting.splice(0).forEach((resolve) => resolve());
  await waitFor(() => expect(waiting).toHaveLength(2));
  waiting.splice(0).forEach((resolve) => resolve());
  expect((await result).map((row) => row.asset_id)).toEqual(ids);
  expect(peak).toBe(4);
  expect(sizes).toEqual([64, 64, 64, 64, 64, 1]);
});

it("uses refreshed revisions after saving Hidden setup before the hide batch", async () => {
  const access = new HiddenAccess("scoped", vi.fn());
  access.configured = false;
  const hides: [string, string | null][] = [];
  const hidden = new Set<string>();
  let refreshed = false;
  stubPhotoFetch(async (url, init) => {
    if (url.endsWith("/hide")) {
      hides.push([url, new Headers(init.headers).get("If-Match")]);
      const id = url.split("/").at(-2)!;
      hidden.add(id);
      return Response.json({ id, revision: Number(new Headers(init.headers).get("If-Match")) + 1 });
    }
    return response(
      refreshed
        ? [
            { ...photo(1), revision: 9 },
            { ...photo(2), revision: 7 },
          ].filter((row) => !hidden.has(row.asset_id))
        : [],
    );
  });
  const photos = new Photos("scoped", vi.fn(), false, undefined, { hiddenAccess: access });
  photos.items = [photo(1), { ...photo(2), revision: 7 }];
  photos.started = true;
  photos.selectLoaded();
  const write = photos.setHidden("photo-1");
  await waitFor(() => expect(access.setupPrompt).toBeDefined());
  expect(photos.hiding).toBe(true);
  expect(hides).toEqual([]);
  refreshed = true;
  await photos.refresh();
  access.setupPrompt!.done("saved");
  await write;
  expect(hides).toEqual([
    ["/api/v1/photos/assets/photo-1/hide", "9"],
    ["/api/v1/photos/assets/photo-2/hide", "7"],
  ]);
  expect(photos.hiding).toBe(false);
  expect(photos.items).toEqual([]);
  expect(photos.actionError).toBe("");
  photos.dispose();
});

it.each([true, undefined])(
  "hides without a setup prompt when configured=%s",
  async (configured) => {
    const hides: [string, string | null][] = [];
    stubPhotoFetch(async (url, init) => {
      if (url.endsWith("/photos/assets/query")) return response([]);
      if (!url.endsWith("/hide")) throw new Error(`Unexpected request: ${url}`);
      hides.push([url, new Headers(init.headers).get("If-Match")]);
      return Response.json({ id: "photo-1", revision: 2 });
    });
    const access = new HiddenAccess("scoped", vi.fn());
    access.configured = configured;
    const photos = new Photos("scoped", vi.fn(), false, undefined, { hiddenAccess: access });
    photos.items = [photo(1)];
    await photos.setHidden("photo-1");
    expect(hides).toEqual([["/api/v1/photos/assets/photo-1/hide", "1"]]);
    expect(photos.actionError).toBe("");
    expect(photos.hiding).toBe(false);
    expect(access.setupPrompt).toBeUndefined();
    photos.dispose();
  },
);

it.each([true, false])(
  "validates selection added during refresh eligibility lookup, eligible=%s",
  async (eligible) => {
    const photos = new Photos("scoped", vi.fn());
    photos.items = [photo(1), photo(2)];
    photos.selectLoaded(["photo-1"]);
    let finish!: (response: Response) => void;
    const checked: string[][] = [];
    stubPhotoFetch(async (_url, init) => {
      const ids = JSON.parse(String(init.body)).query.filters.asset_ids as string[] | undefined;
      if (!ids) return response([photo(3), photo(4)]);
      checked.push(ids);
      if (ids.includes("photo-1")) return new Promise<Response>((resolve) => (finish = resolve));
      return response(eligible ? [{ ...photo(2), revision: 5 }] : []);
    });
    const refreshing = photos.refresh(undefined, true);
    await waitFor(() => expect(finish).toBeDefined());
    photos.select("photo-2", new MouseEvent("click", { ctrlKey: true }), ["photo-1", "photo-2"]);
    finish(response([photo(1)]));
    await refreshing;
    expect(checked).toEqual([["photo-1"], ["photo-2"]]);
    expect([...photos.selectedIDs]).toEqual(eligible ? ["photo-1", "photo-2"] : ["photo-1"]);
    if (eligible)
      expect(photos.trashTargets.find((row) => row.asset_id === "photo-2")?.revision).toBe(5);
    photos.dispose();
  },
);

it("clears a timeline error only when a retry succeeds", async () => {
  const counts = vi
    .spyOn(snapshots, "fetchPhotoTimeline")
    .mockRejectedValueOnce(new Error("Scope unavailable"))
    .mockRejectedValueOnce(new Error("Still unavailable"))
    .mockResolvedValueOnce(photoTimelineCounts([["2024-02-29", 1]]));
  const photos = new Photos("scoped", vi.fn());
  await photos.loadTimeline();
  expect(photos.timelineError).toBe("Scope unavailable");
  const retry = photos.loadTimeline();
  expect(photos.timelineError).toBe("Scope unavailable");
  await retry;
  expect(photos.timelineError).toBe("Still unavailable");
  await photos.loadTimeline();
  expect(photos.timelineError).toBe("");
  expect(photos.timeline?.total).toBe(1);
  expect(counts).toHaveBeenCalledTimes(3);
  photos.dispose();
});

it.each([undefined, "map"] as const)(
  "loads timeline counts after setQuery except for Map; projection=%s",
  async (projection) => {
    const timeline = vi.mocked(snapshots.fetchPhotoTimeline);
    stubPhotoFetch(async () => response([]));
    const photos = new Photos("scoped", vi.fn(), false, photoQuery, { projection });
    await photos.setQuery({ ...photoQuery, text: "Synthetic" });
    await waitFor(() => expect(photos.timelineLoading).toBe(false));
    expect(timeline).toHaveBeenCalledTimes(projection === "map" ? 0 : 1);
    photos.dispose();
  },
);

it("retains the loaded prefix when the old tail moves to the front", async () => {
  const rows = Array.from({ length: 500 }, (_, index) => photo(index + 1));
  const photos = new Photos("scoped", vi.fn());
  photos.items = rows;
  photos.total = 500;
  photos.started = true;
  const moved = { ...rows[499]!, capture_time: "2026-10-24T12:00:00" };
  const ordered = [moved, ...rows.slice(0, 499)];
  stubPhotoFetch(async (_url, init) => {
    const request = JSON.parse(String(init.body));
    return Response.json(
      request.cursor
        ? { items: ordered.slice(250), total: 500 }
        : { items: ordered.slice(0, 250), total: 500, next_cursor: "second-page" },
    );
  });
  await photos.refresh(undefined, true);
  expect(photos.items.map((row) => row.asset_id)).toEqual(ordered.map((row) => row.asset_id));
  photos.dispose();
});

it.each([
  "hidden fallback",
  "empty",
  "selection plus select-all",
  "all pages after a refresh",
] as const)("keeps actionScope within its accepted scope: %s", async (mode) => {
  const photos = new Photos("scoped", vi.fn(), mode === "hidden fallback", {
    ...photoQuery,
    mode: "semantic",
    text: mode === "hidden fallback" ? "sunset OR zzz" : "sunset",
    ...(mode === "selection plus select-all" && {
      sort: { field: "relevance", direction: "desc" } as const,
    }),
  });
  try {
    if (mode === "hidden fallback" || mode === "empty") {
      photos.fallbackReason = mode === "hidden fallback" ? "hidden_photos" : "";
      photos.snapshotID = mode === "hidden fallback" ? "" : "frozen";
      photos.items = mode === "empty" ? [] : [photo(1), photo(2)];
      photos.total = photos.items.length;
      photos.started = true;
      const scope = await photos.actionScope();
      if (mode === "empty") {
        expect(scope).toBeUndefined();
      } else {
        expect(scope).toEqual({
          query: {
            ...photoQuery,
            mode: "lexical",
            text: "sunset OR zzz",
            sort: { field: "relevance", direction: "desc" },
          },
          asset_ids: [],
        });
      }
    } else if (mode === "selection plus select-all") {
      photos.items = [photo(1)];
      photos.total = 2;
      photos.started = true;
      photos.cursor = "page-two";
      photos.snapshotID = "image-snapshot";
      vi.spyOn(api, "listPhotoAssets").mockResolvedValue({
        items: [photo(2)],
        total: 2,
        facets: [],
        relevance_available: true,
        snapshot_id: "image-snapshot",
      });
      photos.selectLoaded();
      expect(photos.scope()).toEqual({ asset_ids: ["photo-1"] });
      expect(await photos.actionScope(true)).toEqual({ query: photoQuery, asset_ids: ["photo-1"] });
      await photos.selectAllResults();
      expect(photos.scope()).toEqual({ asset_ids: [photo(1).asset_id, photo(2).asset_id] });
      expect(await photos.actionScope(true)).toEqual({
        query: photoQuery,
        asset_ids: ["photo-1", "photo-2"],
      });
    } else {
      let finish!: (response: Response) => void;
      const firstPage = {
        items: [photo(1)],
        total: 2,
        snapshot_id: "accepted",
        next_cursor: "page-two",
      };
      const fetcher = vi
        .fn()
        .mockResolvedValueOnce(Response.json(firstPage))
        .mockImplementationOnce(() => new Promise<Response>((resolve) => (finish = resolve)))
        .mockResolvedValueOnce(
          Response.json({ items: [photo(2)], total: 2, snapshot_id: "accepted" }),
        );
      stubPhotoFetch(fetcher);
      await photos.loadMore();
      const refreshing = photos.refresh(undefined, true);
      await waitFor(() => expect(finish).toBeDefined());
      expect(photos.backgroundRefresh).toBe(true);
      expect(photos.loading).toBe(true);
      expect(photos.cursor).toBe("page-two");
      const scope = photos.actionScope();
      finish(Response.json(firstPage));
      await refreshing;
      expect(await scope).toEqual({
        query: photoQuery,
        asset_ids: ["photo-1", "photo-2"],
      });
      expect(fetcher).toHaveBeenCalledTimes(3);
      expect(JSON.parse(fetcher.mock.calls[2]![1].body)).toMatchObject({
        cursor: "page-two",
        snapshot_id: "accepted",
      });
    }
  } finally {
    photos.dispose();
  }
});

it("retains accepted Meaning matches and selection while live refresh hydrates their display facts", async () => {
  const mode = "semantic";
  let changed = false;
  const read = vi.spyOn(api, "listPhotoAssets").mockImplementation(async (request) => {
    const accepted = !changed || request.snapshot_id === "accepted";
    return {
      items: accepted
        ? [photo(2), { ...photo(1), revision: changed ? 2 : 1, rating: changed ? 5 : 0 }]
        : [photo(3), photo(1)],
      total: 2,
      facets: [],
      relevance_available: true,
      snapshot_id: accepted ? "accepted" : "replacement",
    };
  });
  const photos = new Photos("scoped", vi.fn(), false, {
    ...photoQuery,
    mode,
    text: "sunset",
  });
  await photos.loadMore();
  await photos.selectAllResults();
  changed = true;
  await photos.refresh(undefined, true);
  expect(photos.snapshotID).toBe("accepted");
  expect(photos.items.map((row) => row.asset_id)).toEqual(["photo-2", "photo-1"]);
  expect([...photos.selectedIDs]).toEqual(["photo-2", "photo-1"]);
  expect(photos.items[1]).toMatchObject({ revision: 2, rating: 5 });
  expect(read.mock.calls.at(-1)?.[0]).toMatchObject({ snapshot_id: "accepted" });
  await photos.refresh();
  expect(photos.snapshotID).toBe("replacement");
  expect(photos.items.map((row) => row.asset_id)).toEqual(["photo-3", "photo-1"]);
  expect([...photos.selectedIDs]).toEqual(["photo-1"]);
  expect(photos.allResults).toBe(false);
  photos.dispose();
});

it("refreshes after a change with and without an accepted snapshot", async () => {
  const photos = new Photos("scoped", vi.fn());
  const refresh = vi.spyOn(photos, "refresh").mockResolvedValue(true);
  photos.snapshotID = "accepted";
  await photos.refreshAfterChange();
  expect(refresh).toHaveBeenCalledExactlyOnceWith(undefined, true);
  refresh.mockClear();
  photos.snapshotID = "";
  await photos.refreshAfterChange();
  expect(refresh).toHaveBeenCalledExactlyOnceWith();
  photos.dispose();
});

it("continues a metadata fallback with the captured query", async () => {
  const mode = "semantic";
  const read = vi.spyOn(api, "listPhotoAssets").mockImplementation(async (request) => ({
    items: [photo(request.cursor ? 2 : 1)],
    total: 2,
    facets: [],
    relevance_available: true,
    requested_mode: mode,
    actual_mode: "lexical",
    fallback_reason: "provider_unavailable",
    snapshot_id: "fallback-snapshot",
    next_cursor: request.cursor ? undefined : "fallback-tail",
  }));
  const photos = new Photos("scoped", vi.fn(), false, {
    ...photoQuery,
    mode,
    text: "sunset",
  });
  photos.filtersOpen = true;
  await photos.loadMore();
  const captured = read.mock.calls[0][0].query;
  await photos.loadMore();
  expect(read.mock.calls.at(-1)?.[0]).toMatchObject({
    query: captured,
    snapshot_id: "fallback-snapshot",
    cursor: "fallback-tail",
  });
  expect(photos.items.map((row) => row.asset_id)).toEqual(["photo-1", "photo-2"]);
  photos.dispose();
});

it.each(["reload", "revalidateAuthored"] as const)(
  "keeps ranked Map membership during %s when retrieval is unavailable",
  async (operation) => {
    const gps_bounds = { south: "0", west: "0", north: "1", east: "1" };
    const read = vi.spyOn(api, "listPhotoAssets").mockImplementation(async (request) => ({
      items: request.projection ? [] : [photo(1)],
      map_items: request.query.text ? [] : [mapPhoto(1)],
      total: request.query.text ? 0 : 1,
      facets: [],
      relevance_available: false,
    }));
    const photos = new Photos(
      "scoped",
      vi.fn(),
      false,
      {
        ...photoQuery,
        mode: "semantic",
        text: "sunset",
        filters: { gps_bounds, rating_min: 4 },
      },
      { projection: "map" },
    );
    photos.snapshotID = "ranked-map";
    photos.started = true;
    photos.total = 1;
    photos.items = [mapPhoto(1)];
    if (operation === "reload") {
      await photos.reload("photo-1", new AbortController().signal);
      expect(photos.items.map((row) => row.asset_id)).toEqual(["photo-1"]);
      expect(photos.total).toBe(1);
    } else {
      photos.items = [];
      photos.trashTargets = [photo(1)];
      photos.selectLoaded(["photo-1"]);
      expect(await photos.revalidateAuthored(() => true)).toBe(true);
    }
    expect(read.mock.calls[0][0].query).toEqual({
      ...photoQuery,
      filters: { gps_bounds, asset_ids: ["photo-1"] },
    });
    expect([...photos.selectedIDs]).toEqual(operation === "reload" ? [] : ["photo-1"]);
    photos.dispose();
  },
);

it("keeps relevance order across refresh and fallback", async () => {
  const mode = "semantic";
  let fallback = false;
  const read = vi.spyOn(api, "listPhotoAssets").mockImplementation(async () => {
    if (fallback)
      return {
        items: [photo(1)],
        total: 1,
        facets: [],
        relevance_available: true,
        actual_mode: "lexical" as const,
        fallback_reason: "provider_unavailable",
        snapshot_id: "fallback-snapshot",
      };
    return {
      items: [photo(1), photo(2)],
      total: 2,
      relevance_available: true,
      snapshot_id: "full-snapshot",
      facets: [],
    };
  });
  const photos = new Photos("scoped", vi.fn(), false, {
    ...photoQuery,
    mode,
    text: "sunset",
    sort: { field: "capture_time", direction: "desc" },
  });
  await photos.loadMore();
  expect(read.mock.calls[0][0].query.sort).toEqual({ field: "relevance", direction: "desc" });
  expect(photos.query.sort).toEqual({ field: "relevance", direction: "desc" });
  fallback = true;
  await photos.refresh();
  const calls = read.mock.calls.length;
  await photos.setSort({ field: "capture_time", direction: "desc" });
  expect(read).toHaveBeenCalledTimes(calls);
  fallback = false;
  await photos.setQuery({ ...photos.query, sort: { field: "capture_time", direction: "desc" } });
  expect(photos.query.sort).toEqual({ field: "relevance", direction: "desc" });
  expect(photos.canJump).toBe(false);
  expect(photos.items.map((item) => item.asset_id)).toEqual(["photo-1", "photo-2"]);
  expect(photos.snapshotID).toBe("full-snapshot");
  photos.dispose();
});

function photoTimelineTransitionFixture(initialMode: Query["mode"], deferCounts = false) {
  const metadataFacet = {
    dimension: "camera",
    available: true,
    total: 7,
    values: [{ key: "metadata", label: "Metadata", count: 7, selected: false }],
  };
  const timeline = {
    dimension: "capture_day",
    available: true,
    total: 7,
    values: [],
    missing: 0,
    other: 0,
    reason: "",
  };
  let finish!: (value: snapshots.PhotoTimelineCounts) => void;
  const counts = vi.spyOn(snapshots, "fetchPhotoTimeline").mockImplementation(() =>
    deferCounts
      ? new Promise((resolve) => {
          finish = resolve;
        })
      : Promise.resolve({ facets: [timeline] } as unknown as snapshots.PhotoTimelineCounts),
  );
  let fallback = false;
  vi.spyOn(api, "listPhotoAssets").mockImplementation(async (request) =>
    request.facets?.length
      ? { items: [], total: 7, facets: [metadataFacet], relevance_available: true }
      : {
          items: [photo(1)],
          total: 1,
          facets: [],
          relevance_available: true,
          ...(request.query.mode === "lexical"
            ? { actual_mode: "lexical" }
            : fallback
              ? {
                  actual_mode: "lexical",
                  fallback_reason: "provider_unavailable",
                  snapshot_id: "fallback-snapshot",
                }
              : { snapshot_id: "ranked" }),
        },
  );
  const photos = new Photos("scoped", vi.fn(), false, {
    ...photoQuery,
    mode: initialMode,
    text: "sunset",
  });
  return {
    photos,
    metadataFacet,
    timeline,
    counts,
    setFallback(value: boolean) {
      fallback = value;
    },
    finish(value: snapshots.PhotoTimelineCounts) {
      finish(value);
    },
  };
}

it("does not load timeline counts for a Meaning fallback", async () => {
  const state = photoTimelineTransitionFixture("semantic");
  await state.photos.loadMore();
  state.setFallback(true);
  await state.photos.refresh();
  expect(state.photos.snapshotID).toBe("fallback-snapshot");
  expect(state.photos.timeline).toBeUndefined();
  expect(state.counts).not.toHaveBeenCalled();
  state.photos.dispose();
});

it("loads timeline counts after Meaning switches to Metadata", async () => {
  const state = photoTimelineTransitionFixture("semantic");
  await state.photos.loadMore();
  await state.photos.setQuery({ ...photoQuery });
  await vi.waitFor(() => expect(state.photos.timeline?.total).toBe(7));
  expect(state.counts).toHaveBeenCalledOnce();
  expect(state.counts.mock.calls[0][1].mode).toBe("lexical");
  expect(vi.mocked(api.listPhotoAssets).mock.calls.at(-1)?.[0].snapshot_id).toBeUndefined();
  state.photos.dispose();
});

it("drops a late metadata timeline when Meaning starts", async () => {
  const state = photoTimelineTransitionFixture("lexical", true);
  await state.photos.loadMore();
  state.photos.resume();
  expect(state.counts).toHaveBeenCalledOnce();
  await state.photos.setQuery({ ...state.photos.query, mode: "semantic" });
  state.finish({ facets: [state.timeline] } as unknown as snapshots.PhotoTimelineCounts);
  await vi.waitFor(() => expect(state.photos.timelineLoading).toBe(false));
  expect(state.photos.timeline).toBeUndefined();
  state.photos.dispose();
});

it("clears metadata facets when Meaning starts from the filter panel", async () => {
  const state = photoTimelineTransitionFixture("lexical");
  state.photos.filtersOpen = true;
  await state.photos.loadMore();
  state.photos.resume();
  await vi.waitFor(() => {
    expect(state.photos.timeline?.total).toBe(7);
    expect(state.photos.facets).toEqual([state.metadataFacet]);
  });
  await state.photos.setQuery({ ...state.photos.query, mode: "semantic" });
  expect(state.photos.snapshotID).toBe("ranked");
  expect(state.photos.timeline).toBeUndefined();
  expect(state.photos.facets).toEqual([]);
  state.photos.dispose();
});

it("limits rejects to selected captured photos", async () => {
  const photos = new Photos("scoped", vi.fn(), false, {
    ...photoQuery,
    mode: "semantic",
    text: "sunset",
  });
  photos.snapshotID = "accepted";
  const preflight = vi.spyOn(api, "preflightPhotoRejects").mockResolvedValue(rejectsPreview());
  await photos.previewRejects();
  expect(preflight).not.toHaveBeenCalled();
  photos.rejectsSelectionLimit = 64;
  photos.selection.selectedIDs = new Set(["photo-1"]);
  await photos.previewRejects(true);
  expect(preflight).toHaveBeenCalledWith(
    expect.objectContaining({
      query: expect.objectContaining({ filters: { asset_ids: ["photo-1"] } }),
    }),
    expect.anything(),
  );
  photos.dispose();
});
it.each([0, 2])(
  "refreshes stack projections when flag confirmation changes from %s",
  async (confirmed) => {
    const photos = new Photos("scoped", vi.fn());
    photos.items = [
      { ...photo(1), stack: { asset_ids: ["photo-1", "photo-2"], representative_id: "photo-1" } },
    ];
    const before = preparedPhoto(1);
    const result = photos.metadataChanged({
      receipt_id: "confirmation",
      before: [{ ...before, values: { ...before.values, confirmed_fields: confirmed } }],
      after: [
        {
          ...before,
          revision: 2,
          values: { ...before.values, confirmed_fields: confirmed === 0 ? 2 : 0 },
        },
      ],
    });
    expect(result.stacksUnresolved).toBe(true);
    photos.dispose();
  },
);

it("selects newly refreshed photos when paging after Metadata closes", async () => {
  const photos = new Photos("scoped", vi.fn());
  try {
    photos.items = [photo(1), photo(2)];
    photos.started = true;
    await photos.selectAllResults();
    photos.authored.targets = [preparedPhoto(1), preparedPhoto(2)];
    stubPhotoFetch(async (_url, init) =>
      JSON.parse(String(init.body)).cursor === "after-refresh"
        ? response([photo(4)])
        : response([photo(3), photo(1), photo(2)], "after-refresh"),
    );

    expect(await photos.refresh(undefined, true)).toBe(true);
    photos.authored.reset();
    await photos.loadMore();

    expect(photos.selectsAll).toBe(true);
    expect([...photos.selection.selectedIDs]).toEqual(["photo-3", "photo-1", "photo-2", "photo-4"]);
  } finally {
    photos.dispose();
  }
});

it.each([false, true])("grows backing select-all IDs while paging, targets=%s", async (targets) => {
  const photos = new Photos("scoped", vi.fn());
  photos.items = [photo(1)];
  photos.started = true;
  photos.cursor = "next";
  await photos.selectAllResults();
  const selected = photos.selectedIDs;
  if (targets) photos.authored.targets = [preparedPhoto(1)];
  const fetcher = vi.fn().mockResolvedValue(response([photo(2)], "last"));
  stubPhotoFetch(fetcher);
  const sizes: number[] = [];
  const stop = targets ? undefined : observeSelectionSize(photos, (size) => sizes.push(size));
  await tick();
  await photos.loadMore();
  expect(photos.allResults).toBe(true);
  expect(photos.selectsAll).toBe(!targets);
  expect([...photos.selection.selectedIDs]).toEqual(["photo-1", "photo-2"]);
  if (!targets) expect(photos.selectedIDs).toBe(selected);
  expect(photos.items).toHaveLength(2);
  await tick();
  if (!targets) expect(sizes.at(-1)).toBe(2);
  stop?.();
  photos.dispose();
});
