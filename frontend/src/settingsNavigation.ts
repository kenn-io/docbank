import { getContext, setContext } from "svelte";
import { webURL } from "./web-path.js";

const key = Symbol("settings-navigation");

export const provideSettingsNavigation = (open: (section: string) => void) => setContext(key, open);

/** A same-tab link into Settings; outside the app it falls back to a plain link. */
export function settingsLink(section: string) {
  const open = getContext<((section: string) => void) | undefined>(key);
  return {
    href: webURL(`/settings#${section}`),
    onclick: (event: MouseEvent) => {
      if (!open || event.button !== 0 || event.ctrlKey || event.metaKey || event.shiftKey) return;
      event.preventDefault();
      open(section);
    },
  };
}
