import { fixedTempDir, fixedWriteFile, screenshot, expect, test } from "./fixed-inputs";
import { execFile } from "node:child_process";
import { rm } from "node:fs/promises";
import { tmpdir } from "node:os";
import path from "node:path";
import { promisify } from "node:util";
import { fileURLToPath } from "node:url";
import { createSyntheticCameraFiles } from "./camera-fixture";
import { emulateColorScheme } from "./color-scheme";

const exec = promisify(execFile);
const repository = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "../..");
const binary =
  process.env.DOCBANK_SCREENSHOT_BINARY ??
  path.join(repository, "bin", process.platform === "win32" ? "docbank.exe" : "docbank");
const output = process.env.DOCBANK_SCREENSHOT_DIR;
if (!output) throw new Error("DOCBANK_SCREENSHOT_DIR is required");

test("photo import progress and cancellation are visible", async ({ page }) => {
  const workspace = await fixedTempDir(path.join(tmpdir(), "docbank-photo-import-screenshot-"));
  const vault = path.join(workspace, "vault");
  const lock = path.join(workspace, "locks");
  const source = path.join(workspace, "camera");
  const run = async (...args: string[]) =>
    (
      await exec(binary, args, {
        cwd: repository,
        env: {
          ...process.env,
          DOCBANK_HOME: vault,
          DOCBANK_LOCK_DIR: lock,
          DOCBANK_SCREENSHOT_IMPORT_CHECKPOINT: process.env.DOCBANK_FIXED_EPOCH ? "2" : undefined,
        },
        timeout: 60_000,
      })
    ).stdout.trim();
  try {
    await createSyntheticCameraFiles(
      path.join(source, "trip"),
      process.env.DOCBANK_FIXED_EPOCH ? 8 : 2000,
    );
    await fixedWriteFile(path.join(source, "trip", "IMG_0001.ARW"), Buffer.from("synthetic-raw"), {
      mode: 0o600,
    });
    const webURL = await run("web", "--no-browser");
    await page.goto(webURL, { waitUntil: "domcontentloaded" });
    await page.getByRole("button", { name: "System", exact: true }).click();
    await page.getByRole("tab", { name: "Running now", exact: true }).click();
    await run("photos", "import", source, "/Photos/Trip");
    await page.getByRole("button", { name: "Refresh background jobs" }).click();
    const progress = page.getByRole("progressbar", { name: "Importing photos progress" });
    await expect(progress).toBeVisible();
    const cancel = page.getByRole("button", { name: /^Cancel Importing photos/ });
    await expect(cancel).toBeVisible();
    const processed = expect.poll(async () => {
      await page.getByRole("button", { name: "Refresh background jobs" }).click();
      return Number(await progress.getAttribute("aria-valuenow"));
    });
    if (process.env.DOCBANK_FIXED_EPOCH) {
      await processed.toBe(2);
      await expect(page.getByText("1 running", { exact: true })).toBeVisible();
    } else {
      await processed.toBeGreaterThan(0);
    }
    await expect(page.getByRole("button", { name: "Refresh background jobs" })).toBeEnabled();
    const drawer = page.getByRole("dialog", { name: "System" });
    await cancel.scrollIntoViewIfNeeded();
    await screenshot(drawer, { path: path.join(output, "web-photo-import-dark.png") });
    await screenshot(page, { path: path.join(output, "web-photo-import-body.png") });
    for (const width of [1280, 768, 400]) {
      await page.setViewportSize({ width, height: 960 });
      await cancel.scrollIntoViewIfNeeded();
      await screenshot(drawer, { path: path.join(output, `web-photo-import-${width}-dark.png`) });
      await emulateColorScheme(page, "light");
      await screenshot(drawer, { path: path.join(output, `web-photo-import-${width}-light.png`) });
      await emulateColorScheme(page, "dark");
    }
    await cancel.click();
    await expect(page.getByText(/^Cancelled$/)).toBeVisible();
    await expect(page.getByText("Nothing running", { exact: true })).toBeVisible();
    await emulateColorScheme(page, "light");
    await screenshot(drawer, { path: path.join(output, "web-photo-import-light.png") });
    await page.setViewportSize({ width: 400, height: 960 });
    await emulateColorScheme(page, "dark");
    await screenshot(drawer, { path: path.join(output, "web-photo-import-mobile-dark.png") });
  } finally {
    await run("daemon", "stop");
    await rm(workspace, { recursive: true, force: true });
  }
});
