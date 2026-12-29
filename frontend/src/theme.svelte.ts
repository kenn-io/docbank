import { getThemeMode, initTheme } from "@kenn-io/kit-ui";

export function startTheme() {
  initTheme({ storageKey: "docbank-theme" });

  $effect.root(() => {
    $effect(() => {
      document.cookie = `docbank-theme=${getThemeMode()}; Domain=docbank.localhost; Path=/; Max-Age=31536000; SameSite=Strict`;
    });
  });
}
