import { expect, test } from "@playwright/test";
import { mkdir, mkdtemp } from "node:fs/promises";
import path from "node:path";
import { photoFixture, repository } from "./photo-fixture.js";

test("uses the host theme and preserves standalone colors", async ({ page }) => {
  await mkdir(path.join(repository, ".superpowers"), { recursive: true });
  const fixture = photoFixture(await mkdtemp(path.join(repository, ".superpowers", "host-theme-")));
  try {
    const background = () => page.evaluate(() => getComputedStyle(document.body).backgroundColor);
    await page.goto(await fixture.run("web", "--no-browser"));
    await expect.poll(background).toBe("rgb(0, 0, 0)");
    await page.emulateMedia({ colorScheme: "light" });
    await expect.poll(background).toBe("rgb(240, 240, 238)");
    await page.addInitScript(() => {
      Object.assign(globalThis, { __KIT_UI_HOST_THEME__: "quiet" });
    });
    await page.reload();
    await expect.poll(background).toBe("rgb(247, 248, 250)");
    await page.emulateMedia({ colorScheme: "dark" });
    await expect.poll(background).toBe("rgb(21, 22, 24)");
  } finally {
    await fixture.dispose();
  }
});
