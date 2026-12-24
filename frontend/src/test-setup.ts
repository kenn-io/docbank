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
  beforeEach(() => {
    if (!("scrollIntoView" in Element.prototype))
      Object.assign(Element.prototype, { scrollIntoView() {} });
  });
}
