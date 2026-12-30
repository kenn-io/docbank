import { beforeEach } from "vite-plus/test";

// jsdom has no media-query evaluator. Individual responsive tests supply matches.
if (typeof window !== "undefined") {
  window.matchMedia = (media: string) =>
    Object.assign(new EventTarget(), {
      media,
      matches: false,
      onchange: null,
      addListener() {},
      removeListener() {},
    }) as MediaQueryList;
  // jsdom has no layout, so neither of these exists. Tests that watch them install their own.
  window.ResizeObserver = class {
    observe() {}
    unobserve() {}
    disconnect() {}
  };
  // No layout means no intersections. Tests exercising scrolling supply their own entries.
  window.IntersectionObserver = class {
    readonly root = null;
    readonly rootMargin = "0px";
    readonly scrollMargin = "0px";
    readonly thresholds = [0];
    observe() {}
    unobserve() {}
    disconnect() {}
    takeRecords(): IntersectionObserverEntry[] {
      return [];
    }
  };
  // jsdom has no animations. The photo map's clusters use them to move markers.
  Object.assign(Element.prototype, { animate() {}, getAnimations: () => [] });
  beforeEach(() => {
    if (!("scrollIntoView" in Element.prototype))
      Object.assign(Element.prototype, { scrollIntoView() {} });
  });
}
