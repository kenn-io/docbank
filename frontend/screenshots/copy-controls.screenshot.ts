import { expect, test } from "@playwright/test";
import { execFile } from "node:child_process";
import { mkdtemp, mkdir, readFile, readdir, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import path from "node:path";
import { promisify } from "node:util";
import { fileURLToPath } from "node:url";

const exec = promisify(execFile);
const repository = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "../..");
const binary = process.env.DOCBANK_SCREENSHOT_BINARY ?? path.join(repository, "bin", "docbank");

test("audit identifiers wrap and copy in a narrow drawer", async ({ browser }) => {
  const workspace = await mkdtemp(path.join(tmpdir(), "docbank-copy-controls-"));
  const vault = path.join(workspace, "vault");
  const env = {
    ...process.env,
    DOCBANK_HOME: vault,
    DOCBANK_LOCK_DIR: path.join(workspace, "locks"),
    DOCBANK_TELEMETRY_ENABLED: "0",
  };
  const run = async (...args: string[]) =>
    (await exec(binary, args, { cwd: repository, env, timeout: 60_000 })).stdout.trim();
  const context = await browser.newContext({
    viewport: { width: 1440, height: 960 },
    deviceScaleFactor: 2,
    permissions: ["clipboard-read", "clipboard-write"],
    colorScheme: "dark",
  });
  const page = await context.newPage();
  try {
    const source = path.join(workspace, "Reports");
    await mkdir(source);
    await writeFile(path.join(source, "sample.txt"), "Synthetic document.\n");
    await run("add", source, "--dest", "/");
    const original = JSON.parse(await run("stat", "/Reports/sample.txt", "--json"));
    const preview = JSON.parse(await run("audit", "enable", "/Reports", "--json"));
    await run(
      "audit",
      "enable",
      "--run",
      "--token",
      preview.preview_token,
      "--acknowledge-permanent-retention",
      "--json",
    );
    const replacement = path.join(workspace, "replacement.txt");
    await writeFile(replacement, "Synthetic replacement.\n");
    await run("put", replacement, "/Reports/sample.txt");
    await run("document", "revert", "/Reports/sample.txt", original.current_version_id);
    await run("tag", "create", "Review");
    await run("tag", "assign", "Review", "/Reports/sample.txt");
    const issued = new URL(await run("web", "--no-browser"));
    const runtimeName = (await readdir(vault)).find((name) => /^daemon\.\d+\.json$/.test(name));
    if (!runtimeName) throw new Error("Synthetic daemon runtime record missing");
    const runtime = JSON.parse(await readFile(path.join(vault, runtimeName), "utf8"));
    const api = `http://${runtime.address}`;
    const headers = { "X-Api-Key": runtime.metadata.api_key };
    const node = await fetch(`${api}/api/v1/nodes/${original.id}`, { headers }).then((response) =>
      response.json(),
    );
    const provenance = await fetch(`${api}/api/v1/nodes/${original.id}/provenance`, {
      method: "POST",
      headers: { ...headers, "Content-Type": "application/json", "If-Match": `"${node.revision}"` },
      body: JSON.stringify({
        source_kind: "cli",
        source_description: "Synthetic import",
        original_path: "/reports/sample.txt",
      }),
    });
    expect(provenance.status).toBe(201);
    await page.goto(issued.toString());
    await page.getByRole("row").filter({ hasText: "Reports" }).click();
    await page.getByRole("button", { name: "Open", exact: true }).click();
    await page.getByRole("row").filter({ hasText: "sample.txt" }).click();
    await page.getByRole("button", { name: "Protected, open Audit history" }).click();
    const drawer = page.getByRole("dialog", {
      name: "Permanent audit history for /Reports/sample.txt",
    });
    await expect(drawer.getByText("Complete event authority")).toBeVisible();
    await page.setViewportSize({ width: 320, height: 800 });
    const labels = new Set<string>();
    const events = drawer
      .getByRole("list", { name: "Permanent document history" })
      .getByRole("button");
    for (let i = 0; i < (await events.count()); i++) {
      await events.nth(i).click();
      if (process.env.DOCBANK_COPY_CONTROLS_DIR && i === 0) {
        const heading = drawer.getByText("Complete event authority");
        await heading.evaluate((element) => element.scrollIntoView({ block: "start" }));
        const titleBounds = await heading.boundingBox();
        const scopeBounds = await drawer
          .getByRole("button", { name: /^Copy scope ID:/ })
          .boundingBox();
        if (!titleBounds || !scopeBounds) throw new Error("Audit event bounds missing");
        const y = Math.max(0, Math.floor(titleBounds.y - 24));
        await page.screenshot({
          path: path.join(process.env.DOCBANK_COPY_CONTROLS_DIR, "audit-event.png"),
          clip: {
            x: 0,
            y,
            width: 320,
            height: Math.ceil(scopeBounds.y + scopeBounds.height - y + 8),
          },
          animations: "disabled",
        });
      }
      if (
        process.env.DOCBANK_COPY_CONTROLS_DIR &&
        (await drawer.getByText("Attached metadata").isVisible())
      ) {
        await drawer.locator(".attachment").screenshot({
          path: path.join(process.env.DOCBANK_COPY_CONTROLS_DIR, `audit-${i}.png`),
          animations: "disabled",
        });
      }
      const controls = drawer.getByRole("button", {
        name: /^Copy (event ID|operation ID|scope ID|prior version ID|resulting version ID|source version ID|baseline digest|tag ID|provenance ID|ingest ID):/,
      });
      for (let j = 0; j < (await controls.count()); j++) {
        const control = controls.nth(j);
        const label = await control.getAttribute("aria-label");
        if (!label) throw new Error("Copy control lacks a name");
        labels.add(label.slice(5, label.indexOf(":")));
        await control.scrollIntoViewIfNeeded();
        const geometry = await control.locator(".kit-copy-value__value").evaluate((element) => ({
          width: element.clientWidth,
          scrollWidth: element.scrollWidth,
          height: element.clientHeight,
          scrollHeight: element.scrollHeight,
        }));
        expect(geometry.scrollWidth, label).toBeLessThanOrEqual(geometry.width);
        expect(geometry.scrollHeight, label).toBeLessThanOrEqual(geometry.height);
        await control.click();
        await expect
          .poll(() => page.evaluate(() => navigator.clipboard.readText()))
          .toBe(label.slice(label.indexOf(":") + 2));
      }
    }
    for (const label of [
      "event ID",
      "operation ID",
      "scope ID",
      "prior version ID",
      "resulting version ID",
      "source version ID",
      "tag ID",
      "provenance ID",
      "ingest ID",
    ])
      expect(labels.has(label), label).toBe(true);
  } finally {
    await context.close();
    await run("daemon", "stop");
    await rm(workspace, { recursive: true, force: true });
  }
});
