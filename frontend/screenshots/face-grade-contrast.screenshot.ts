import { expect, test } from "@playwright/test";
import { mkdir } from "node:fs/promises";
import path from "node:path";
import { photoFixture, repository } from "./photo-fixture.js";
import { expectReadableTones } from "./tone-contrast.js";
import { fixedTempDir } from "./fixed-inputs";

test("keeps face grades readable in both themes", async ({ page }) => {
  await mkdir(path.join(repository, ".superpowers"), { recursive: true });
  const fixture = photoFixture(
    await fixedTempDir(path.join(repository, ".superpowers", "face-grades-proof-")),
  );
  try {
    await fixture.seed(3, "--face-grades");
    const url = new URL(await fixture.run("web", "--no-browser"));
    url.pathname = "/photos";
    await page.goto(url.href);
    await page.getByRole("button", { name: "Cull", exact: true }).click();
    const cull = page.getByRole("dialog", { name: "Cull photos" });
    await cull.getByRole("button", { name: "Show Synthetic-photo-00003.jpg", exact: true }).click();
    const grades = cull.getByRole("region", { name: "Face closeups" }).locator(".grade");
    await expect(grades).toHaveText(["green", "yellow", "red"]);
    await expectReadableTones(page, [
      [grades.nth(0), "success"],
      [grades.nth(1), "warning"],
      [grades.nth(2), "danger"],
    ]);
  } finally {
    await fixture.dispose();
  }
});
