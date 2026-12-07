import { expect, test } from "@playwright/test";
import { mkdir, mkdtemp } from "node:fs/promises";
import path from "node:path";
import { photoFixture, repository } from "./photo-fixture.js";

test("uses the host theme and preserves standalone colors", async ({ page }) => {
  await mkdir(path.join(repository, ".superpowers"), { recursive: true });
  const fixture = photoFixture(await mkdtemp(path.join(repository, ".superpowers", "host-theme-")));
  try {
    await fixture.seed(2);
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

    await page.emulateMedia({ colorScheme: "dark" });
    const navigation = page.getByRole("navigation", { name: "Docbank navigation" });
    await navigation.getByRole("button", { name: "All files" }).click();
    const rows = page.locator(".browser tbody tr");
    await expect(rows).toHaveCount(2);
    await rows.first().click();
    await rows.last().hover();
    const selectedFill = await rows.first().evaluate((row) => getComputedStyle(row).backgroundColor);
    const hoverFill = await rows.last().evaluate((row) => getComputedStyle(row).backgroundColor);
    expect(selectedFill).not.toBe(hoverFill);
    await page.mouse.move(1000, 900);
    await page.emulateMedia({ colorScheme: "light" });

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
    const row = table.getByRole("row").nth(1);
    await expect(row).toBeVisible();
    await row.click();
    const quietSelected = await row.evaluate((item) => getComputedStyle(item).backgroundColor);
    const otherRow = table.getByRole("row").nth(2);
    await otherRow.hover();
    const quietHover = await otherRow.evaluate((item) => getComputedStyle(item).backgroundColor);
    expect(quietSelected).not.toBe(quietHover);
    const edges = await table.evaluate((wrapper) => {
      const outer = wrapper.getBoundingClientRect();
      const inner = wrapper.querySelector("tbody tr")!.getBoundingClientRect();
      return [inner.left - outer.left, outer.right - inner.right];
    });
    expect(edges).toEqual([0, 0]);
    await page.mouse.move(1000, 900);
    const divider = page.getByRole("separator", { name: "Resize document inspector" });
    const placement = await divider.evaluate((handle) => {
      const bounds = handle.getBoundingClientRect();
      const line = getComputedStyle(handle, "::before");
      const panel = handle.parentElement!.nextElementSibling!.getBoundingClientRect();
      return {
        lineRight: bounds.left + parseFloat(line.left) + parseFloat(line.width),
        panelLeft: panel.left,
        lineWidth: line.width,
        content: line.content,
      };
    });
    expect(placement.content).toBe('\"\"');
    expect(placement.lineWidth).toBe("1px");
    expect(placement.lineRight).toBe(placement.panelLeft);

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

test("hosted vault tables have no outline in Quiet dark", async ({ page }) => {
  await mkdir(path.join(repository, ".superpowers"), { recursive: true });
  const fixture = photoFixture(
    await mkdtemp(path.join(repository, ".superpowers", "hosted-theme-")),
  );
  const vaultID = "22222222-2222-4222-8222-abcdef012345";
  const revision = "a".repeat(64);
  const root = {
    id: 1,
    name: "/",
    path: "/",
    kind: "dir",
    size: 0,
    revision: 1,
    created_at: "2026-10-01T00:00:00Z",
    modified_at: "2026-10-01T00:00:00Z",
  };
  const file = {
    ...root,
    id: 2,
    parent_id: 1,
    name: "report.txt",
    path: "/report.txt",
    kind: "file",
  };
  try {
    await page.addInitScript(() => {
      Object.assign(globalThis, { __KIT_UI_HOST_THEME__: "quiet" });
      Object.assign(globalThis, {
        WebSocket: class {
          static OPEN = 1;
          readyState = 0;
          addEventListener() {}
          removeEventListener() {}
          close() {}
        },
      });
    });
    await page.route("**/api/v1/providers", (route) =>
      route.fulfill({
        json: {
          providers: [
            {
              name: "work",
              origin: "https://vaults.example.org",
              browser_origin: "https://app.example.org",
              config_revision: revision,
            },
          ],
        },
      }),
    );
    await page.route("**/api/v1/providers/work/vaults", (route) =>
      route.fulfill({
        json: {
          provider: "work",
          config_revision: revision,
          enabled: true,
          can_create: true,
          vaults: [{ id: vaultID, name: "Team Vault" }],
        },
      }),
    );
    await page.route(`**/hosted/work/${vaultID}/api/v1/path?*`, (route) =>
      route.fulfill({ json: root }),
    );
    await page.route(`**/hosted/work/${vaultID}/api/v1/nodes/1/children?*`, (route) =>
      route.fulfill({
        json: {
          directory: root,
          items: [file, { ...file, id: 3, name: "notes.txt", path: "/notes.txt" }],
          total: 2,
          limit: 1000,
          offset: 0,
        },
      }),
    );
    await page.route(`**/hosted/work/${vaultID}/api/v1/nodes/2`, (route) =>
      route.fulfill({ json: file }),
    );
    await page.route(`**/hosted/work/${vaultID}/api/v1/nodes/3`, (route) =>
      route.fulfill({ json: { ...file, id: 3, name: "notes.txt", path: "/notes.txt" } }),
    );
    await page.route(`**/hosted/work/${vaultID}/api/v1/nodes/2/versions?*`, (route) =>
      route.fulfill({ json: { items: [], total: 0, limit: 5, offset: 0 } }),
    );
    await page.route(`**/hosted/work/${vaultID}/api/v1/nodes/3/versions?*`, (route) =>
      route.fulfill({ json: { items: [], total: 0, limit: 5, offset: 0 } }),
    );
    const url = new URL(await fixture.run("web", "--no-browser"));
    url.pathname = `/vaults/work/${vaultID}`;
    await page.goto(url.href);
    const table = page.locator(".hosted-browser .kit-table-wrapper");
    await expect(table.getByText("report.txt")).toBeVisible();
    await expect(page.locator("html")).toHaveAttribute("data-kit-theme", "quiet");
    await table.getByText("report.txt").click();
    const selectedRow = table.getByRole("row").filter({ hasText: "report.txt" });
    const hoveredRow = table.getByRole("row").filter({ hasText: "notes.txt" });
    await hoveredRow.hover();
    const selectedColor = await selectedRow.evaluate(
      (row) => getComputedStyle(row).backgroundColor,
    );
    const hoverColor = await hoveredRow.evaluate((row) => getComputedStyle(row).backgroundColor);
    expect(selectedColor).not.toBe(hoverColor);
    if (process.env.DOCBANK_HOSTED_THEME_SCREENSHOT) {
      await page.screenshot({ path: process.env.DOCBANK_HOSTED_THEME_SCREENSHOT });
    }
    await expect(table).toHaveCSS("border-width", "0px");
    await expect(page.locator(".hosted-browser")).toHaveCSS("border-right-width", "1px");
  } finally {
    await fixture.dispose();
  }
});
