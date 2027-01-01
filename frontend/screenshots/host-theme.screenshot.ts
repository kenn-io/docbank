import { fixedTempDir, expect, test } from "./fixed-inputs";
import { mkdir } from "node:fs/promises";
import path from "node:path";
import { photoFixture, repository } from "./photo-fixture.js";

for (const source of ["localStorage", "cookie"]) {
  test(`paints dark from ${source} before the app loads on a light system`, async ({ page }) => {
    await mkdir(path.join(repository, ".superpowers"), { recursive: true });
    const fixture = photoFixture(
      await fixedTempDir(path.join(repository, ".superpowers", "first-paint-")),
    );
    try {
      await page.emulateMedia({ colorScheme: "light" });
      if (source === "cookie") {
        await page
          .context()
          .addCookies([
            { name: "docbank-theme", value: "dark", domain: ".docbank.localhost", path: "/" },
          ]);
      } else {
        await page.addInitScript(() => localStorage.setItem("docbank-theme", "dark"));
      }
      await page.route("**/assets/index-*.js", (route) => route.abort());
      const url = await fixture.run("web", "--no-browser");
      const [script] = await Promise.all([
        source === "cookie" ? page.waitForResponse("**/assets/restore-theme.js") : null,
        page.goto(url),
      ]);
      if (script) {
        expect(await script.headerValue("cache-control")).toBe("no-store");
      }
      await expect(page.locator("#app")).toBeEmpty();
      await expect(page.locator("body")).toHaveCSS("background-color", "rgb(12, 13, 16)");
    } finally {
      await fixture.dispose();
    }
  });
}

test("keeps the saved dark theme when the early script fails to load", async ({ page }) => {
  await mkdir(path.join(repository, ".superpowers"), { recursive: true });
  const fixture = photoFixture(
    await fixedTempDir(path.join(repository, ".superpowers", "theme-fallback-")),
  );
  try {
    await page.emulateMedia({ colorScheme: "light" });
    await page
      .context()
      .addCookies([
        { name: "docbank-theme", value: "dark", domain: ".docbank.localhost", path: "/" },
      ]);
    await page.route("**/assets/restore-theme.js", (route) => route.abort());
    await page.goto(await fixture.run("web", "--no-browser"));
    await expect(page.locator("#app")).not.toBeEmpty();
    await expect.soft(page.locator("body")).toHaveCSS("background-color", "rgb(12, 13, 16)");
    expect(await page.evaluate(() => document.cookie)).toContain("docbank-theme=dark");
  } finally {
    await fixture.dispose();
  }
});

test("uses the host theme and preserves standalone colors", async ({ page }) => {
  await mkdir(path.join(repository, ".superpowers"), { recursive: true });
  const fixture = photoFixture(
    await fixedTempDir(path.join(repository, ".superpowers", "host-theme-")),
  );
  try {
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

    await page.setViewportSize({ width: 390, height: 960 });
    const wrappedCommand = page.locator(".kit-copy-command__text");
    await expect(wrappedCommand).toBeVisible();
    const [indent, textOffset] = await wrappedCommand.evaluate((element) => {
      const words = [...element.querySelectorAll("span")];
      const first = words[0]!.getBoundingClientRect();
      const range = document.createRange();
      range.selectNodeContents(words[0]!);
      const next = words
        .map((word) => word.getBoundingClientRect())
        .find((rect) => rect.top > first.top);
      return [next ? next.left - first.left : 0, range.getBoundingClientRect().left - first.left];
    });
    expect(indent).toBeGreaterThan(10);
    expect(textOffset).toBeCloseTo(0, 1);
    await page.setViewportSize({ width: 1440, height: 960 });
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

test("wrapped command uses the mono font token", async ({ page }) => {
  await mkdir(path.join(repository, ".superpowers"), { recursive: true });
  const fixture = photoFixture(
    await fixedTempDir(path.join(repository, ".superpowers", "cmd-font-")),
  );
  try {
    await page.goto(await fixture.run("web", "--no-browser"));
    await page.setViewportSize({ width: 390, height: 960 });
    const wrappedCommand = page.locator(".kit-copy-command__text");
    await expect(wrappedCommand).toBeVisible();
    const fonts = await wrappedCommand.evaluate((element) => {
      const reference = document.createElement("span");
      reference.style.fontFamily = "var(--font-mono)";
      element.parentElement!.append(reference);
      const result = [getComputedStyle(element).fontFamily, getComputedStyle(reference).fontFamily];
      reference.remove();
      return result;
    });
    expect(fonts[0]).toBe(fonts[1]);
  } finally {
    await fixture.dispose();
  }
});

test("file table has no side borders or shadow", async ({ page }) => {
  await mkdir(path.join(repository, ".superpowers"), { recursive: true });
  const fixture = photoFixture(
    await fixedTempDir(path.join(repository, ".superpowers", "table-edges-")),
  );
  try {
    await fixture.seed(1);
    await page.addInitScript(() => {
      Object.assign(globalThis, { __KIT_UI_HOST_THEME__: "quiet" });
    });
    await page.goto(await fixture.run("web", "--no-browser"));
    const table = page.locator(".browser .kit-table-wrapper");
    await expect(table.getByRole("row").nth(1)).toBeVisible();
    await expect(table).toHaveCSS("border-top-width", "1px");
    await expect(table).toHaveCSS("border-left-width", "0px");
    await expect(table).toHaveCSS("border-right-width", "0px");
    await expect(table).toHaveCSS("box-shadow", "none");
  } finally {
    await fixture.dispose();
  }
});

test("inspector divider aligns with the table and panel", async ({ page }) => {
  await mkdir(path.join(repository, ".superpowers"), { recursive: true });
  const fixture = photoFixture(
    await fixedTempDir(path.join(repository, ".superpowers", "divider-")),
  );
  try {
    await fixture.seed(1);
    await page.goto(await fixture.run("web", "--no-browser"));
    await expect(page.locator(".browser .kit-table-wrapper").getByRole("row").nth(1)).toBeVisible();
    const divider = page.getByRole("separator", { name: "Resize document inspector" });
    const placement = await divider.evaluate((handle) => {
      const bounds = handle.getBoundingClientRect();
      const line = getComputedStyle(handle, "::before");
      const panel = handle.parentElement!.nextElementSibling!.getBoundingClientRect();
      const table = document.querySelector(".browser .kit-table-wrapper")!;
      const tableRight = table.getBoundingClientRect().right;
      return {
        lineRight: bounds.left + parseFloat(line.left) + parseFloat(line.width),
        lineLeft: bounds.left + parseFloat(line.left),
        panelLeft: panel.left,
        tableRight,
      };
    });
    expect(placement.lineRight).toBeCloseTo(placement.panelLeft, 1);
    expect(placement.tableRight).toBeCloseTo(placement.lineLeft, 1);
  } finally {
    await fixture.dispose();
  }
});

test("hosted vault tables have no outline in quiet dark", async ({ page }) => {
  await mkdir(path.join(repository, ".superpowers"), { recursive: true });
  const fixture = photoFixture(
    await fixedTempDir(path.join(repository, ".superpowers", "hosted-theme-")),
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
    await page.addInitScript((hostTheme) => {
      Object.assign(globalThis, { __KIT_UI_HOST_THEME__: hostTheme });
    }, "quiet");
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
          items: [file],
          total: 1,
          limit: 1000,
          offset: 0,
        },
      }),
    );
    await page.route(`**/hosted/work/${vaultID}/api/v1/nodes/2`, (route) =>
      route.fulfill({ json: file }),
    );
    await page.route(`**/hosted/work/${vaultID}/api/v1/nodes/2/versions?*`, (route) =>
      route.fulfill({ json: { items: [], total: 0, limit: 5, offset: 0 } }),
    );
    const url = new URL(await fixture.run("web", "--no-browser"));
    url.pathname = `/vaults/work/${vaultID}`;
    await page.goto(url.href);
    const table = page.locator(".hosted-browser .kit-table-wrapper");
    await expect(table.getByText("report.txt")).toBeVisible();
    await expect(table).toHaveCSS("border-width", "0px");
    await expect(table).toHaveCSS("box-shadow", "none");
  } finally {
    await fixture.dispose();
  }
});

test("keeps the picked theme across browser and daemon restarts", async ({ browser, page }) => {
  await mkdir(path.join(repository, ".superpowers"), { recursive: true });
  const fixture = photoFixture(
    await fixedTempDir(path.join(repository, ".superpowers", "theme-restart-")),
  );
  try {
    const toggle = page.getByRole("button", { name: /^Change theme/ });
    await page.emulateMedia({ colorScheme: "light" });
    await page.goto(await fixture.run("web", "--no-browser"));
    await expect(toggle).toHaveAccessibleName("Change theme (current: System)");
    await toggle.click();
    await toggle.click();
    await expect(toggle).toHaveAccessibleName("Change theme (current: Dark)");

    const hostname = new URL(page.url()).hostname;
    const state = await page.context().storageState();
    await page.close();
    await fixture.run("daemon", "stop");

    // A clean browser exit drops session cookies but keeps the profile's local storage.
    const reopened = await browser.newPage({
      colorScheme: "light",
      storageState: { ...state, cookies: state.cookies.filter((cookie) => cookie.expires !== -1) },
    });
    try {
      await reopened.goto(await fixture.run("web", "--no-browser"));
      expect(new URL(reopened.url()).hostname).not.toBe(hostname);
      await expect(
        reopened.getByRole("button", { name: "Change theme (current: Dark)" }),
      ).toBeVisible();
    } finally {
      await reopened.close();
    }
  } finally {
    await fixture.dispose();
  }
});

test("uses the latest theme when reopening another vault", async ({ page }) => {
  await mkdir(path.join(repository, ".superpowers"), { recursive: true });
  const prefix = path.join(repository, ".superpowers", "theme-vault-");
  const first = photoFixture(await fixedTempDir(prefix));
  const second = photoFixture(await fixedTempDir(prefix));
  try {
    const toggle = page.getByRole("button", { name: /^Change theme/ });
    await page.goto(await first.run("web", "--no-browser"));
    const firstOrigin = new URL(page.url()).origin;
    await toggle.click();
    await expect(toggle).toHaveAccessibleName("Change theme (current: Light)");

    await page.goto(await second.run("web", "--no-browser"));
    await expect(toggle).toHaveAccessibleName("Change theme (current: Light)");
    await toggle.click();
    await expect(toggle).toHaveAccessibleName("Change theme (current: Dark)");

    await page.goto(await first.run("web", "--no-browser"));
    expect(new URL(page.url()).origin).toBe(firstOrigin);
    await expect(toggle).toHaveAccessibleName("Change theme (current: Dark)");
    await toggle.click();
    await expect(toggle).toHaveAccessibleName("Change theme (current: System)");

    await page.goto(await second.run("web", "--no-browser"));
    await expect(toggle).toHaveAccessibleName("Change theme (current: System)");
  } finally {
    await Promise.all([first.dispose(), second.dispose()]);
  }
});
