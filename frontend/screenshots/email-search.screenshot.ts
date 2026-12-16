import { fixedTempDir, screenshot, expect, test } from "./fixed-inputs";
import { writeFile, mkdir } from "node:fs/promises";
import { tmpdir } from "node:os";
import path from "node:path";
import { photoFixture } from "./photo-fixture.js";

if (process.env.DOCBANK_EMAIL_SEARCH_PHONE) {
  test.use({ viewport: { width: 400, height: 900 }, hasTouch: true });
}

test("finds email by body, sender, and subject", async ({ page }) => {
  test.setTimeout(150_000);
  const workspace = await fixedTempDir(path.join(tmpdir(), "docbank-email-search-"));
  const fixture = photoFixture(workspace);
  try {
    const source = path.join(workspace, "invoice.eml");
    await writeFile(
      source,
      "From: Zelda Quux <zelda@example.test>\r\nSubject: Quarterly marmot invoice\r\nContent-Type: text/plain\r\n\r\nPlease pay the attached bill.",
    );
    await fixture.run("add", source, "--dest", "/");
    await expect
      .poll(
        async () => {
          const result = JSON.parse(await fixture.run("search", "bill", "--json")) as {
            hits?: unknown[];
          };
          return result.hits?.length;
        },
        { timeout: 90_000 },
      )
      .toBe(1);
    await page.goto(await fixture.run("web", "--no-browser"));
    const search = page.getByRole("searchbox", { name: "Search documents" });
    const row = page.getByRole("row").filter({ hasText: "invoice.eml" });
    for (const term of ["bill", "Zelda", "marmot", "Zelda bill"]) {
      // Clear the previous result so a stale row can't satisfy this term.
      await search.fill("nomatchquokka");
      await search.press("Enter");
      await expect(row).toHaveCount(0);
      await search.fill(term);
      await search.press("Enter");
      if (term === "Zelda" && process.env.DOCBANK_EMAIL_SEARCH_CAPTURE) {
        await page.waitForTimeout(1000);
        await mkdir(process.env.DOCBANK_EMAIL_SEARCH_CAPTURE, { recursive: true });
        await search.blur();
        await screenshot(page, {
          path: path.join(process.env.DOCBANK_EMAIL_SEARCH_CAPTURE, "sender.png"),
          clip: { x: 0, y: 0, width: Math.min(980, page.viewportSize()!.width), height: 400 },
        });
      }
      await expect(row).toHaveCount(1);
    }
  } finally {
    await fixture.dispose();
  }
});
