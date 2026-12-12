import { Setting } from "@kenn-io/kit-ui";

const prefix = "docbank.panelWidth.";
const widthSetting = (name: string) =>
  new Setting<number | undefined>(prefix + name, undefined, {
    parse(text) {
      const value = Number(text);
      return /^\d+(?:\.\d+)?$/.test(text) && Number.isFinite(value) && value > 0
        ? value
        : undefined;
    },
  });

export function watchWidth(element: HTMLElement, onwidth: (width: number) => void) {
  if (typeof ResizeObserver === "undefined") return;
  const observer = new ResizeObserver(([entry]) => {
    if (entry) onwidth(entry.contentRect.width);
  });
  observer.observe(element);
  return () => observer.disconnect();
}

// A saved width is a number of pixels; anything else means "use the default".
export function readPanelWidth(name: string): number | undefined {
  return widthSetting(name).value;
}

export function savePanelWidth(name: string, width: number | undefined): void {
  const setting = widthSetting(name);
  if (width === undefined) setting.reset();
  else setting.set(Math.round(width));
}

export function clampPanelWidth(width: number, min: number, max: number): number {
  return Math.round(Math.min(Math.max(width, min), Math.max(min, max)));
}
