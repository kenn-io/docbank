import { fixedTempDir, expect, test } from "./fixed-inputs";
import { writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import path from "node:path";
import { photoFixture } from "./photo-fixture.js";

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
      const response = page.waitForResponse((response) => {
        const url = new URL(response.url());
        return (
          url.pathname === "/api/v1/search" && url.searchParams.get("q") === term && response.ok()
        );
      });
      await search.press("Enter");
      await response;
      await expect(row).toHaveCount(1);
    }
  } finally {
    await fixture.dispose();
  }
});
