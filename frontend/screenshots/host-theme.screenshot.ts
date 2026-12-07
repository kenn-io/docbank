import { expect, test } from "@playwright/test";
import { mkdir, mkdtemp } from "node:fs/promises";
import path from "node:path";
import { photoFixture, repository } from "./photo-fixture.js";

test("uses the host theme and preserves standalone colors", async ({ page }) => {
  await mkdir(path.join(repository, ".superpowers"), { recursive: true });
  const fixture = photoFixture(await mkdtemp(path.join(repository, ".superpowers", "host-theme-")));
  try {
    await fixture.seed(1);
    const background = () => page.evaluate(() => getComputedStyle(document.body).backgroundColor);
    const textColor = () => page.evaluate(() => getComputedStyle(document.body).color);
    const bodyFontSize = () => page.evaluate(() => getComputedStyle(document.body).fontSize);
    const activeNavBackground = () =>
      page.evaluate(() => {
        const current = document.querySelector<HTMLElement>('.nav-item[aria-current="page"]');
        return current ? getComputedStyle(current).backgroundColor : "";
      });
    const rootToken = (name: string) =>
      page.evaluate(
        (prop) => getComputedStyle(document.documentElement).getPropertyValue(prop).trim(),
        name,
      );

    const url = await fixture.run("web", "--no-browser");
    await page.goto(url);

    // Standalone defaults: kit-ui dark/light canvas, Docbank kit.app base font
    // size, active nav fill, forced touch type scale, and high contrast.
    await expect.poll(background).toBe("rgb(12, 13, 16)");
    await expect.poll(activeNavBackground).toBe("rgb(29, 31, 40)");
    await expect.poll(bodyFontSize).toBe("14px");

    await page.evaluate(() => document.documentElement.classList.add("kit-type-touch"));
    await expect.poll(bodyFontSize).toBe("16px");
    await page.evaluate(() => document.documentElement.classList.remove("kit-type-touch"));
    await expect.poll(bodyFontSize).toBe("14px");

    await page.emulateMedia({ colorScheme: "light" });
    await expect.poll(background).toBe("rgb(240, 240, 238)");
    await expect.poll(activeNavBackground).toBe("rgb(231, 231, 227)");

    // Fallback host theme name (quiet).
    await page.addInitScript(() => {
      let current: unknown = null;
      const listeners = new Set<(value: unknown) => void>();
      Object.assign(globalThis, {
        __KIT_UI_HOST_THEME__: "quiet",
        __KIT_UI_HOST_THEME_CHOICE__: {
          subscribe(run: (value: unknown) => void) {
            listeners.add(run);
            run(current);
            return () => listeners.delete(run);
          },
        },
        __setTestHostTheme(next: unknown) {
          current = next;
          for (const run of listeners) run(current);
        },
      });
    });
    await page.goto("about:blank");
    await page.goto(await fixture.run("web", "--no-browser"));
    await expect.poll(background).toBe("rgb(247, 248, 250)");
    await page.emulateMedia({ colorScheme: "dark" });
    await expect.poll(background).toBe("rgb(21, 22, 24)");
    await page
      .getByRole("navigation", { name: "Docbank navigation" })
      .getByRole("button", { name: "All files" })
      .click();
    const table = page.locator(".browser .kit-table-wrapper");
    await expect(table.getByRole("row").nth(1)).toBeVisible();
    const edges = await table.evaluate((wrapper) => {
      const outer = wrapper.getBoundingClientRect();
      const inner = wrapper.querySelector("tbody tr")!.getBoundingClientRect();
      return [inner.left - outer.left, outer.right - inner.right];
    });
    expect(edges).toEqual([0, 0]);

    // Live host choice: built-in workspace theme (manila).
    await page.evaluate(() => {
      (globalThis as unknown as { __setTestHostTheme: (v: unknown) => void }).__setTestHostTheme(
        "manila",
      );
    });
    await expect.poll(background).toBe("rgb(33, 30, 26)");
    await expect.poll(activeNavBackground).toBe("rgb(55, 51, 44)");
    await page.emulateMedia({ colorScheme: "light" });
    await expect.poll(background).toBe("rgb(235, 230, 218)");

    // Live host choice: KitHostTheme tokens in @layer kit.host override both
    // kit.tokens and Docbank's @layer kit.app retuning, without leaking light
    // values into dark mode or breaking high contrast.
    await page.evaluate(() => {
      (globalThis as unknown as { __setTestHostTheme: (v: unknown) => void }).__setTestHostTheme({
        name: "harbor",
        tokens: {
          light: {
            "--bg-primary": "#e9eef2",
            "--text-primary": "#223344",
            "--font-size-md": "0.9375rem",
            "--radius-md": "10px",
          },
          dark: {
            "--bg-primary": "#1a2128",
            "--text-primary": "#d8e2ec",
            "--font-size-md": "0.9375rem",
            "--radius-md": "10px",
          },
        },
      });
    });
    await expect.poll(background).toBe("rgb(233, 238, 242)");
    await expect.poll(textColor).toBe("rgb(34, 51, 68)");
    await expect.poll(bodyFontSize).toBe("15px");
    await expect.poll(() => rootToken("--radius-md")).toBe("10px");

    await page.evaluate(() => document.documentElement.classList.add("high-contrast"));
    await expect.poll(textColor).toBe("rgb(0, 0, 0)");

    await page.emulateMedia({ colorScheme: "dark" });
    await expect.poll(background).toBe("rgb(26, 33, 40)");
    await expect.poll(textColor).toBe("rgb(216, 226, 236)");

    await page.evaluate(() => document.documentElement.classList.add("high-contrast"));
    await expect.poll(textColor).toBe("rgb(255, 255, 255)");
  } finally {
    await fixture.dispose();
  }
});
