import { execFileSync } from "node:child_process";
import { mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { afterAll, beforeAll, expect, it } from "vite-plus/test";

let folder: string;
beforeAll(() => {
  folder = mkdtempSync(path.join(tmpdir(), "docbank-no-real-waits-"));
  writeFileSync(
    path.join(folder, ".oxlintrc.json"),
    JSON.stringify({
      jsPlugins: [path.resolve("scripts/no-real-waits.mjs")],
      categories: { correctness: "off" },
      rules: { "docbank/no-real-waits": "error" },
    }),
  );
});
afterAll(() => rmSync(folder, { recursive: true, force: true }));

function rejected(code: string): boolean {
  const file = path.join(folder, "case.ts");
  writeFileSync(file, code);
  try {
    // npm installs oxlint as a .cmd file on Windows, which needs a shell.
    const shell = process.platform === "win32";
    const args = ["-c", path.join(folder, ".oxlintrc.json"), file];
    execFileSync("oxlint", shell ? args.map((arg) => `"${arg}"`) : args, { stdio: "pipe", shell });
    return false;
  } catch (cause) {
    const output = String((cause as { stdout: Buffer }).stdout);
    if (!output.includes("no-real-waits")) throw new Error(output, { cause });
    return true;
  }
}

it.each([
  "setTimeout(() => { resolve(); }, 50);",
  "setTimeout(\n  resolve,\n  250,\n);",
  "window.setTimeout(resolve, delay);",
  "vi.useFakeTimers(); setTimeout(resolve, 100);",
  "await page.waitForTimeout(300);",
  'await page.waitForLoadState("networkidle");',
  'import { setTimeout as wait } from "node:timers/promises";',
  'import * as timers from "node:timers"; timers.setTimeout(resolve, 100);',
  'const { setTimeout: wait } = await import("timers/promises");',
  'const wait = require("node:timers/promises").setTimeout;',
])("rejects %s", (code) => expect(rejected(code)).toBe(true));

it.each([
  "setTimeout(resolve, 0);",
  "setTimeout(resolve);",
  "setTimeout(() => call(1, 2), 0);",
  "test.setTimeout(240_000);",
  'await page.waitForLoadState("load");',
])("accepts %s", (code) => expect(rejected(code)).toBe(false));
