import { expect, type Page } from "@playwright/test";

// emulateMedia returns before the page's prefers-color-scheme listener moves
// the root `dark` class, so a check or capture right after it still sees the
// previous theme. Wait for the page to apply the requested one.
export async function emulateColorScheme(page: Page, theme: "light" | "dark") {
  await page.emulateMedia({ colorScheme: theme });
  await expect
    .poll(() => page.evaluate(() => document.documentElement.classList.contains("dark")))
    .toBe(theme === "dark");
}
