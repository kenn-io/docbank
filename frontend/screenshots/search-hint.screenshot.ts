import { expect, test } from "@playwright/test";
import { execFile } from "node:child_process";
import { mkdtemp, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import path from "node:path";
import { promisify } from "node:util";
import { repository } from "./photo-fixture.js";

const exec = promisify(execFile);

test.use({
  viewport: { width: 400, height: 860 },
  deviceScaleFactor: 2,
  hasTouch: true,
  isMobile: true,
});

for (const { state, bytes, phrase } of [
  { state: "download", bytes: 295_000_000, phrase: "Downloads 295 MB once" },
  { state: "cached", bytes: 0, phrase: "Already on this computer" },
]) {
  test(`keeps the ${state} phrase together in the phone search hint`, async ({ page }) => {
    const workspace = await mkdtemp(path.join(tmpdir(), "docbank-search-hint-"));
    const binary = process.env.DOCBANK_SCREENSHOT_BINARY ?? path.join(repository, "bin", "docbank");
    const env = {
      ...process.env,
      HOME: workspace,
      DOCBANK_HOME: path.join(workspace, "vault"),
      DOCBANK_LOCK_DIR: path.join(workspace, "locks"),
      DOCBANK_TELEMETRY_ENABLED: "0",
    };
    const run = async (...args: string[]) =>
      (await exec(binary, args, { cwd: repository, env, timeout: 60_000 })).stdout.trim();
    try {
      const source = path.join(workspace, "garden.txt");
      await writeFile(source, "Synthetic garden notes.\n");
      await run("add", source, "--dest", "/");
      await page.route("**/api/v1/processing/local/status", (route) =>
        route.fulfill({
          json: { active: false, provider: "", download_bytes: bytes, restart_required: false },
        }),
      );
      await page.goto(await run("web", "--no-browser"));
      const search = page.getByRole("searchbox", { name: "Search documents" });
      await search.fill("garden");
      await search.press("Enter");
      const hint = page.locator(".banner.search-note");
      await expect(hint.getByRole("button", { name: "Turn on" })).toBeVisible();
      await expect(hint).toContainText(phrase);
      const lines = await hint.evaluate((element, phrase) => {
        const text = element.textContent ?? "";
        const match = new RegExp(phrase.split(" ").join("\\s+")).exec(text);
        if (!match) throw new Error("hint text was not found");
        const tops = (start: number, finish: number) => {
          const walker = document.createTreeWalker(element, NodeFilter.SHOW_TEXT);
          const range = document.createRange();
          let offset = 0;
          let started = false;
          while (walker.nextNode()) {
            const node = walker.currentNode;
            const end = offset + (node.textContent?.length ?? 0);
            if (!started && start < end) {
              range.setStart(node, start - offset);
              started = true;
            }
            if (started && finish <= end) {
              range.setEnd(node, finish - offset);
              return [...new Set([...range.getClientRects()].map((rect) => Math.round(rect.top)))];
            }
            offset = end;
          }
          throw new Error("hint text was incomplete");
        };
        const separator = text.lastIndexOf("·", match.index);
        return {
          phrase: tops(match.index, match.index + match[0].length),
          separator: separator < 0 ? [] : tops(separator, separator + 1),
        };
      }, phrase);
      expect(lines.phrase.length, "the hint phrase should remain on one line").toBe(1);
      expect(lines.separator.length, "the hint should contain a separator").toBe(1);
      expect(lines.separator[0], "the separator should stay with the phrase").toBe(lines.phrase[0]);
    } finally {
      await run("daemon", "stop");
      await rm(workspace, { recursive: true, force: true });
    }
  });
}
