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

test("keeps the download size together in the phone search hint", async ({ page }) => {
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
        json: { active: false, provider: "", download_bytes: 295_000_000, restart_required: false },
      }),
    );
    await page.goto(await run("web", "--no-browser"));
    const search = page.getByRole("searchbox", { name: "Search documents" });
    await search.fill("garden");
    await search.press("Enter");
    const hint = page.locator(".banner.search-note");
    await expect(hint.getByRole("button", { name: "Turn on" })).toBeVisible();
    await expect(hint).toContainText("Downloads 295 MB once");
    const lineCount = await hint.evaluate((element) => {
      const match = /Downloads\s+295\s+MB\s+once/.exec(element.textContent ?? "");
      if (!match) throw new Error("download size text was not found");
      const walker = document.createTreeWalker(element, NodeFilter.SHOW_TEXT);
      const range = document.createRange();
      let offset = 0;
      let started = false;
      while (walker.nextNode()) {
        const node = walker.currentNode;
        const end = offset + (node.textContent?.length ?? 0);
        if (!started && match.index < end) {
          range.setStart(node, match.index - offset);
          started = true;
        }
        if (started && match.index + match[0].length <= end) {
          range.setEnd(node, match.index + match[0].length - offset);
          return new Set([...range.getClientRects()].map((rect) => Math.round(rect.top))).size;
        }
        offset = end;
      }
      throw new Error("download size text was incomplete");
    });
    expect(lineCount, "the download size should remain on one line").toBe(1);
  } finally {
    await run("daemon", "stop");
    await rm(workspace, { recursive: true, force: true });
  }
});
