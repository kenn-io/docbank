import assert from "node:assert/strict";
import { execFileSync, spawn } from "node:child_process";
import { access, mkdtemp, readFile, rm } from "node:fs/promises";
import { tmpdir } from "node:os";
import path from "node:path";
import { createInterface } from "node:readline";
import { fileURLToPath } from "node:url";

const repository = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "../..");
const git = (...args) => execFileSync("git", args, { cwd: repository, encoding: "utf8" }).trim();
console.log(
  `Browser document reader and PDF redaction review: ${git("rev-parse", "HEAD")} (${git("status", "--porcelain") ? "dirty" : "clean"} tree)`,
);
const scratch = await mkdtemp(path.join(tmpdir(), "docbank-redaction-browser-build-"));
let keepScratch = false;
const failures = [];

// CI runs each part in its own job. Without an argument, one run covers them all.
const parts = {
  reader: { specs: ["document-reader", "redaction-numbered"], cases: 7 },
  review: { specs: ["redaction-review"], cases: 2 },
  text: { specs: ["redaction-text"], cases: 1 },
};
const [part] = process.argv.slice(2);
assert.ok(part === undefined || part in parts, `Unknown part ${part}`);
const selected = part === undefined ? Object.values(parts) : [parts[part]];
const specs = selected.flatMap((entry) => entry.specs);
const cases = selected.reduce((total, entry) => total + entry.cases, 0);

function run(command, args, env, timeout, mode) {
  return new Promise((resolve, reject) => {
    const child = spawn(command, args, {
      cwd: repository,
      env,
      timeout,
      stdio: ["ignore", "pipe", "pipe"],
    });
    for (const [input, output] of [
      [child.stdout, process.stdout],
      [child.stderr, process.stderr],
    ]) {
      createInterface({ input }).on("line", (line) => output.write(`[${mode}] ${line}\n`));
    }
    child.on("error", reject);
    child.on("exit", (code, signal) => {
      if (code === 0) resolve();
      else reject(new Error(`${path.basename(command)} ${args[0]} failed (${signal ?? code})`));
    });
  });
}

async function stopAbandonedDaemon(binary, workspace, env) {
  try {
    await access(path.join(workspace, "vault"));
  } catch {
    return;
  }
  const options = {
    cwd: repository,
    env: { ...env, DOCBANK_HOME: path.join(workspace, "vault") },
    encoding: "utf8",
    timeout: 30_000,
  };
  const status = () => JSON.parse(execFileSync(binary, ["daemon", "status", "--json"], options));
  if (status().running) execFileSync(binary, ["daemon", "stop"], options);
  assert.equal(status().running, false, "Synthetic daemon must stop before removing its binary");
}

try {
  if (part === undefined || part === "text") {
    console.log("Checking the web launch file after a daemon restart");
    await run(
      "make",
      ["test", "TEST_PACKAGES=./cmd/docbank", "TEST_RUN=^TestRestartOpenWebOpensLaunchFile$"],
      { ...process.env, CGO_ENABLED: "1", DOCBANK_TELEMETRY_ENABLED: "0" },
      600_000,
      "restart",
    );
  }

  async function runMode(mode, cgo) {
    const binary = path.join(scratch, `docbank-${mode}`);
    const inspector = path.join(scratch, `docbank-page-inspect-${mode}`);
    const workspace = path.join(scratch, mode);
    const report = path.join(scratch, `${mode}.json`);
    const env = {
      ...process.env,
      CGO_ENABLED: cgo,
      DOCBANK_FIXED_EPOCH: undefined,
      DOCBANK_TELEMETRY_ENABLED: "0",
      KENN_NO_PROMO: "1",
      DOCBANK_SCREENSHOT_BINARY: binary,
      DOCBANK_REDACTION_REVIEW_INSPECTOR: inspector,
      DOCBANK_REDACTION_REVIEW_WORKSPACE: workspace,
      DOCBANK_REDACTION_REVIEW_SCREENSHOT_DIR: path.join(
        repository,
        ".superpowers/redaction-review-browser",
        mode,
      ),
      DOCBANK_DOCUMENT_READER_PROOF_DIR: path.join(
        repository,
        ".superpowers/document-reader-browser",
        mode,
      ),
      PLAYWRIGHT_JSON_OUTPUT_FILE: report,
    };
    try {
      await rm(env.DOCBANK_REDACTION_REVIEW_SCREENSHOT_DIR, { recursive: true, force: true });
      console.log(`Building CGO_ENABLED=${cgo} (${mode})`);
      await run(
        "go",
        ["build", "-tags", "fts5", "-o", binary, "./cmd/docbank"],
        env,
        600_000,
        mode,
      );
      await run(
        "go",
        [
          "build",
          "-tags",
          "fts5",
          "-o",
          inspector,
          "./document/pagerender/cmd/docbank-page-inspect",
        ],
        env,
        600_000,
        mode,
      );
      await run(
        process.execPath,
        [
          "frontend/node_modules/@playwright/test/cli.js",
          "test",
          ...specs.map((spec) => `${spec}.screenshot.ts`),
          "--config",
          "frontend/screenshots/playwright.config.ts",
          "--project",
          "chromium",
          // The run requires flaky: 0, so a retry could only hide the first failure.
          "--retries",
          "0",
          "--reporter",
          "list,json",
          "--output",
          path.join(repository, ".superpowers/playwright", mode),
        ],
        env,
        600_000,
        mode,
      );
      const result = JSON.parse(await readFile(report, "utf8"));
      assert.equal(result.errors.length, 0, `${mode} runner errors`);
      if (specs.includes("redaction-numbered")) {
        const results = (suites) =>
          suites.flatMap((suite) => [...(suite.specs ?? []), ...results(suite.suites ?? [])]);
        const recipient = results(result.suites).filter(
          (spec) =>
            spec.title ===
            "downloads recipient ZIPs for completed reviews and imports their numbers",
        );
        assert.equal(recipient.length, 1, `${mode} must include recipient handoff`);
        assert.equal(recipient[0].ok, true, `${mode} recipient handoff must pass`);
      }
      const { expected, unexpected, flaky, skipped } = result.stats;
      assert.deepEqual(
        { expected, unexpected, flaky, skipped },
        { expected: cases, unexpected: 0, flaky: 0, skipped: 0 },
        `${mode} must execute ${cases} passing cases`,
      );
      console.log(`${mode}: executed=${cases} passed=${cases} skipped=0 failed=0`);
    } catch (error) {
      failures.push(mode);
      keepScratch = true;
      console.error(`${mode}: ${error.message}`);
    } finally {
      try {
        await stopAbandonedDaemon(binary, workspace, env);
      } catch (error) {
        keepScratch = true;
        failures.push(`${mode} shutdown`);
        console.error(`${mode}: ${error.message}`);
      }
    }
  }
  await Promise.all([runMode("cgo", "1"), runMode("purego", "0")]);
} finally {
  if (keepScratch) console.error(`Qualification scratch retained at ${scratch}`);
  else await rm(scratch, { recursive: true, force: true });
}
if (failures.length) throw new Error(`Browser PDF redaction review failed: ${failures.join(", ")}`);
