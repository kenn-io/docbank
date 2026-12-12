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
        const dots = [...text.matchAll(/·/g)].map((dot) => dot.index);
        return {
          phrase: tops(match.index, match.index + match[0].length),
          edges: dots.filter((at) => {
            const [before, mark, after] = [at - 2, at, at + 2].map((i) => tops(i, i + 1)[0]);
            return mark !== before || mark !== after;
          }).length,
        };
      }, phrase);
      expect(lines.phrase.length, "the hint phrase should remain on one line").toBe(1);
      expect(lines.edges, "no separator should start or end a line").toBe(0);
    } finally {
      await run("daemon", "stop");
      await rm(workspace, { recursive: true, force: true });
    }
  });
}

test.describe("restart hint", () => {
  test.use({ viewport: { width: 1208, height: 690 }, isMobile: false, hasTouch: false });
  test("keeps spacing around the search profile error action", async ({ page }) => {
    const workspace = await mkdtemp(path.join(tmpdir(), "docbank-search-profiles-"));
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
      await page.route("**/api/v1/processing/profiles**", (route) =>
        route.fulfill({ status: 500, json: { error: "Unavailable" } }),
      );
      await page.goto(await run("web", "--no-browser"));
      const search = page.getByRole("searchbox", { name: "Search documents" });
      await search.fill("garden");
      await search.press("Enter");
      const banner = page
        .locator(".banner.search-note")
        .filter({ has: page.getByRole("button", { name: "Try again" }) });
      await expect(banner).toBeVisible();
      const box = await banner.boundingBox();
      const button = await banner.getByRole("button", { name: "Try again" }).boundingBox();
      expect(button!.y - box!.y).toBeGreaterThanOrEqual(12);
      expect(box!.y + box!.height - button!.y - button!.height).toBeGreaterThanOrEqual(12);
    } finally {
      await run("daemon", "stop");
      await rm(workspace, { recursive: true, force: true });
    }
  });
  test("keeps search results in place when restart is needed", async ({ page }) => {
    const workspace = await mkdtemp(path.join(tmpdir(), "docbank-search-restart-"));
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
    let saved = false;
    try {
      const source = path.join(workspace, "garden.txt");
      await writeFile(source, "Synthetic garden notes.\n");
      await run("add", source, "--dest", "/");
      await page.route("**/api/v1/processing/local/status", (route) =>
        route.fulfill({
          json: {
            active: false,
            provider: "",
            download_bytes: 295_000_000,
            restart_required: saved,
          },
        }),
      );
      await page.route("**/api/v1/processing/local/plans", (route) =>
        route.fulfill({
          json: {
            fingerprint: "f".repeat(64),
            server: "local",
            flow: [],
            download_bytes: 295_000_000,
          },
        }),
      );
      await page.route("**/api/v1/processing/local/setup", (route) => {
        saved = true;
        return route.fulfill({
          json: {
            fingerprint: "f".repeat(64),
            server: "local",
            flow: [],
            download_bytes: 295_000_000,
          },
        });
      });
      await page.goto(await run("web", "--no-browser"));
      const search = page.getByRole("searchbox", { name: "Search documents" });
      await search.fill("garden");
      await search.press("Enter");
      const hint = page.locator(".banner.search-note");
      await expect(hint.getByRole("button", { name: "Turn on" })).toBeVisible();
      const topGap = await hint.evaluate((element) => {
        const walker = document.createTreeWalker(element, NodeFilter.SHOW_TEXT);
        while (walker.nextNode()) {
          const node = walker.currentNode;
          if (!node.textContent?.includes("Search by meaning is off")) continue;
          const range = document.createRange();
          range.selectNodeContents(node);
          return range.getBoundingClientRect().top - element.getBoundingClientRect().top;
        }
        throw new Error("search hint text was not found");
      });
      expect(topGap, "the hint text should keep its original top spacing").toBeLessThanOrEqual(16);
      const result = page.getByText("garden.txt", { exact: true }).first();
      const before = await result.boundingBox();
      await hint.getByRole("button", { name: "Turn on" }).click();
      await expect(hint.getByRole("button", { name: "Restart Docbank" })).toBeVisible();
      const after = await result.boundingBox();
      expect(after!.y).toBe(before!.y);
    } finally {
      await run("daemon", "stop");
      await rm(workspace, { recursive: true, force: true });
    }
  });
});
