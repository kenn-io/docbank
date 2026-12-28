// The fit depends on Leaflet's own size cache and bounds panning, so these run the real library.
import { afterEach, beforeEach, expect, it, vi } from "vite-plus/test";
import { cleanup, render } from "@testing-library/svelte";
import { tick } from "svelte";
import L from "leaflet";
import { mapPhoto } from "./photo-test-fixtures.js";
import PhotoMap from "./PhotoMap.svelte";

let map: L.Map, resized: () => void;
let width: number, height: number;
L.Map.addInitHook(function (this: L.Map) {
  map = this;
});
beforeEach(() => {
  width = 390;
  height = 400;
  vi.spyOn(HTMLElement.prototype, "clientWidth", "get").mockImplementation(() => width);
  vi.spyOn(HTMLElement.prototype, "clientHeight", "get").mockImplementation(() => height);
  vi.stubGlobal(
    "ResizeObserver",
    class {
      constructor(callback: () => void) {
        resized = callback;
      }
      observe() {}
      disconnect() {}
    },
  );
  vi.stubGlobal("fetch", () => new Promise(() => {}));
  // jsdom has no animations, which the cluster group uses to move its markers.
  Object.assign(Element.prototype, { animate: vi.fn(), getAnimations: () => [] });
  vi.stubGlobal("matchMedia", () => ({ matches: true }));
});
afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

const photos = [
  { ...mapPhoto(1), latitude: 40.7, longitude: -74 },
  { ...mapPhoto(2), latitude: 34, longitude: -118 },
  { ...mapPhoto(3), latitude: 41.8, longitude: -87.6 },
];
function setup(items: typeof photos) {
  const props = {
    items,
    session: "tab",
    tiles: {
      tile_url: "/tiles/{z}/{x}/{y}",
      host: "tiles.example.org",
      attribution: "Example",
      max_zoom: 19,
      provider: "custom",
    },
    onopen: vi.fn(),
    onvisible: vi.fn(),
    onview: vi.fn(),
  };
  return { props, view: render(PhotoMap, props) };
}
function current() {
  const { lat, lng } = map.getCenter();
  return { lat, lng, zoom: map.getZoom() };
}
// Wide and tall enough that growing it makes Leaflet pan back inside the world.
async function tallResize() {
  width = 1200;
  height = 800;
  const result = setup([]);
  await tick();
  height = 1100;
  resized();
  await new Promise((resolve) => setTimeout(resolve, 600));
  return result;
}

it("fits photos that arrive after a hidden map is shown but before its resize is reported", async () => {
  width = height = 0;
  const { props, view } = setup([]);
  await tick();
  width = 390;
  height = 400;
  await view.rerender({ ...props, items: photos });
  expect(props.onvisible).toHaveBeenLastCalledWith(photos);
});
it("saves nothing when a resize pans the map before photos arrive", async () => {
  const { props } = await tallResize();
  expect(props.onview).not.toHaveBeenCalled();
});
it("keeps a move made after that resize", async () => {
  const { props, view } = await tallResize();
  map.setView([-30, 100], 4, { animate: false });
  await view.rerender({ ...props, items: photos });
  expect({ zoom: map.getZoom(), lng: Math.round(map.getCenter().lng) }).toEqual({
    zoom: 4,
    lng: 100,
  });
});
it("saves the fitted view when photos are loaded at mount", async () => {
  const { props } = setup(photos);
  await tick();
  expect(props.onview).toHaveBeenLastCalledWith(current());
});
it.each([
  [390, 30],
  [30, 400],
  [390, 48],
])("waits to fit until a %ix%i map has room for the padding", async (narrow, short) => {
  width = narrow;
  height = short;
  const { props } = setup(photos);
  await tick();
  expect(props.onview).not.toHaveBeenCalled();
  width = 390;
  height = 400;
  resized();
  expect(props.onview).toHaveBeenLastCalledWith(current());
  expect(current().zoom).toBeLessThan(12);
  expect(props.onvisible).toHaveBeenLastCalledWith(photos);
});
it("lists photos that arrive while the map is hidden", async () => {
  const { props, view } = setup([]);
  await tick();
  width = height = 0;
  resized();
  await view.rerender({ ...props, items: photos.slice(0, 2) });
  expect(props.onvisible).toHaveBeenLastCalledWith(photos.slice(0, 2));
  await view.rerender({ ...props, items: photos, appendedFrom: photos.slice(0, 2) });
  expect(props.onvisible).toHaveBeenLastCalledWith(photos);
});
it.each(["Enter", " "])("opens a cluster with the %j key", async (key) => {
  const nearby = [
    { ...mapPhoto(1), latitude: 40.7, longitude: -74 },
    { ...mapPhoto(2), latitude: 40.701, longitude: -74.001 },
    { ...mapPhoto(3), latitude: 34, longitude: -118 },
  ];
  const { view } = setup(nearby);
  const cluster = await vi.waitFor(() => {
    const element = view.container.querySelector(".photo-map-cluster");
    expect(element).not.toBeNull();
    return element!;
  });
  const before = map.getZoom();
  cluster.dispatchEvent(new KeyboardEvent("keypress", { key, bubbles: true, cancelable: true }));
  await vi.waitFor(() => expect(map.getZoom()).toBeGreaterThan(before));
});
