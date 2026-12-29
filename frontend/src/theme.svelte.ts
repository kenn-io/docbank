import { getThemeMode, initTheme, setThemeMode } from "@kenn-io/kit-ui";

export function startTheme() {
  initTheme({ storageKey: "docbank-theme" });
  if (!location.hostname.endsWith(".docbank.localhost")) return;

  // The daemon picks a new origin on restart, so localStorage starts empty.
  let lastMode = getThemeMode();
  if (lastMode === "system") {
    const saved = document.cookie.match(/(?:^|;\s*)docbank-theme=([^;]*)/)?.[1];
    if (saved === "light" || saved === "dark") setThemeMode(saved);
  }

  $effect.root(() => {
    $effect(() => {
      const mode = getThemeMode();
      // Reloading an older vault tab shouldn't overwrite a newer choice.
      if (mode === lastMode) return;
      lastMode = mode;
      document.cookie = `docbank-theme=${mode}; Domain=docbank.localhost; Path=/; Max-Age=31536000; SameSite=Strict`;
    });
  });
}
