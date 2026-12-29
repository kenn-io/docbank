import { getThemeMode, initTheme, setThemeMode } from "@kenn-io/kit-ui";

export function startTheme() {
  initTheme({ storageKey: "docbank-theme" });

  // The cookie holds the latest choice across local vaults and daemon restarts.
  const saved = document.cookie.match(/(?:^|;\s*)docbank-theme=([^;]*)/)?.[1];
  if (saved === "light" || saved === "dark" || saved === "system") setThemeMode(saved);

  $effect.root(() => {
    $effect(() => {
      document.cookie = `docbank-theme=${getThemeMode()}; Domain=docbank.localhost; Path=/; Max-Age=31536000; SameSite=Strict`;
    });
  });
}
