import { expect, test } from "@playwright/test";
import { mkdir, mkdtemp, utimes, writeFile } from "node:fs/promises";
import path from "node:path";
import { photoFixture, repository } from "./photo-fixture.js";

test("uses the host theme and preserves standalone colors", async ({ page }) => {
  await mkdir(path.join(repository, ".superpowers"), { recursive: true });
  const workspace = await mkdtemp(path.join(repository, ".superpowers", "host-theme-"));
  const fixture = photoFixture(workspace);
  try {
    const source = path.join(workspace, "synthetic.txt");
    await writeFile(source, "Synthetic document\n");
    const modified = new Date("2025-01-15T12:00:00Z");
    await utimes(source, modified, modified);
    await fixture.run("add", source, "--dest", "/");
    const url = await fixture.run("web", "--no-browser");
    await page.goto(url);
    await expect(page.getByRole("cell", { name: "synthetic.txt", exact: true })).toBeVisible();
    const background = () =>
      page
        .locator("html")
        .evaluate((root) => getComputedStyle(root).getPropertyValue("--bg-primary").trim());
    expect(await background()).toBe("#000");
    await page.emulateMedia({ colorScheme: "light" });
    await expect.poll(background).toBe("#f0f0ee");
    await page.emulateMedia({ colorScheme: "dark" });
    await page.addInitScript(() => {
      Object.assign(globalThis, { __KIT_UI_HOST_THEME__: "quiet" });
    });
    await page.goto("about:blank");
    await page.goto(await fixture.run("web", "--no-browser"));
    await expect(page.locator("html")).toHaveAttribute("data-kit-theme", "quiet");
    await expect(page.getByRole("cell", { name: "synthetic.txt", exact: true })).toBeVisible();
    expect(await background()).toBe("#151618");
    const output = process.env.DOCBANK_SCREENSHOT_DIR;
    if (output) {
      await mkdir(output, { recursive: true });
      await page.evaluate(() => document.fonts.ready);
      await page.screenshot({
        path: path.join(output, "host-quiet-dark.png"),
        animations: "disabled",
        clip: { x: 0, y: 56, width: 976, height: 360 },
      });
    }
    await page.emulateMedia({ colorScheme: "light" });
    await expect.poll(background).toBe("#f7f8fa");
    if (output) {
      await page.screenshot({
        path: path.join(output, "host-quiet-light.png"),
        animations: "disabled",
        clip: { x: 0, y: 56, width: 976, height: 360 },
      });
    }
  } finally {
    await fixture.dispose();
  }
});
