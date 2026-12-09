import { expect, test } from "@playwright/test";
import { mkdir, mkdtemp, readFile, writeFile } from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { photoFixture } from "./photo-fixture.js";

test.skip(
  process.platform !== "linux" || process.env.DOCBANK_WATCHED_FOLDERS_TEST !== "1",
  "Enable the watched-folder flow on Linux",
);

test("folders added in Settings import their files after restart", async ({ page, context }) => {
  test.setTimeout(150_000);
  const workspace = await mkdtemp(path.join(os.tmpdir(), "docbank-watch-flow-"));
  const source = path.join(workspace, "source");
  const launchFile = path.join(workspace, "launch");
  const bin = path.join(workspace, "bin");
  const priorPath = process.env.PATH;
  const priorLaunchFile = process.env.DOCBANK_TEST_LAUNCH_FILE;
  let helperPID = 0;
  const plainSource = path.join(workspace, "plain");
  await mkdir(source, { recursive: true });
  await mkdir(plainSource, { recursive: true });
  await mkdir(bin, { recursive: true });
  await writeFile(
    path.join(bin, "xdg-open"),
    '#!/bin/sh\nprintf "%s\\n%s\\n" "$1" "$PPID" > "$DOCBANK_TEST_LAUNCH_FILE"\n',
    { mode: 0o700 },
  );
  process.env.PATH = `${bin}${path.delimiter}${priorPath ?? ""}`;
  process.env.DOCBANK_TEST_LAUNCH_FILE = launchFile;
  const fixture = photoFixture(workspace);
  try {
    await page.goto(await fixture.run("web", "--no-browser"));
    await page.getByRole("button", { name: "Settings", exact: true }).click();
    await page.getByRole("button", { name: "Watched folders" }).click();
    await page.getByRole("button", { name: "Add folder" }).click();
    await page.getByLabel("Name").fill("inbox");
    await page.getByLabel("Source").fill(`"${source}"`);
    await page.getByRole("button", { name: "Save", exact: true }).click();
    await expect(page.getByText("Restart required")).toBeVisible();
    const configPath = path.join(workspace, "vault", "config.toml");
    const config = await readFile(configPath, "utf8");
    const edited = config.replace(/^exclude\s*=\s*\[\]/m, 'exclude = ["private\\nnotes"]');
    expect(edited).not.toBe(config);
    await writeFile(configPath, edited);
    await page.getByRole("button", { name: "Documents", exact: true }).click();
    await page.getByRole("button", { name: "Settings", exact: true }).click();
    await page.getByRole("button", { name: "Watched folders" }).click();
    await page.getByRole("button", { name: "Edit", exact: true }).click();
    await page.getByLabel("Literal exclusions").fill("cache");
    await page.getByRole("button", { name: "Save", exact: true }).click();
    await expect(page.getByText("Restart required")).toBeVisible();
    expect(await readFile(configPath, "utf8")).toContain('"private\\nnotes"');
    await page.getByRole("button", { name: "Add folder" }).click();
    await page.getByLabel("Name").fill("plain");
    await page.getByLabel("Source").fill(plainSource);
    await page.getByRole("button", { name: "Save", exact: true }).click();
    await expect(page.getByText("Restart required")).toBeVisible();
    const restart = page.getByRole("button", { name: "Restart Docbank" }).click();
    await expect.poll(() => readFile(launchFile, "utf8").catch(() => "")).not.toBe("");
    const [launchURL, pid] = (await readFile(launchFile, "utf8")).trim().split("\n");
    helperPID = Number(pid);
    const handoff = await context.newPage();
    await handoff.goto(launchURL);
    await restart;
    await expect(handoff.getByRole("button", { name: "Settings", exact: true })).toBeVisible({
      timeout: 60_000,
    });
    await handoff.getByRole("button", { name: "Documents", exact: true }).click();
    await expect(handoff.getByText("No documents yet")).toBeVisible();
    await writeFile(path.join(source, "report.txt"), "Synthetic report\n");
    await expect
      .poll(() => fixture.run("document", "stat", "/report.txt", "--json").catch(() => ""), {
        timeout: 90_000,
      })
      .toContain('"name":"report.txt"');
    await writeFile(path.join(plainSource, "plain.txt"), "Synthetic plain\n");
    await expect
      .poll(() => fixture.run("document", "stat", "/plain.txt", "--json").catch(() => ""), {
        timeout: 90_000,
      })
      .toContain('"name":"plain.txt"');
    await handoff.getByRole("button", { name: "Refresh current view" }).click();
    await expect(
      handoff.getByRole("table", { name: "Documents" }).getByText("report.txt", { exact: true }),
    ).toBeVisible({ timeout: 20_000 });
  } finally {
    if (!helperPID) {
      const launch = await readFile(launchFile, "utf8").catch(() => "");
      helperPID = Number(launch.trim().split("\n")[1]) || 0;
    }
    if (helperPID) {
      try {
        process.kill(helperPID, "SIGTERM");
      } catch (error) {
        if ((error as NodeJS.ErrnoException).code !== "ESRCH") throw error;
      }
    }
    try {
      await fixture.dispose();
    } finally {
      if (priorPath === undefined) delete process.env.PATH;
      else process.env.PATH = priorPath;
      if (priorLaunchFile === undefined) delete process.env.DOCBANK_TEST_LAUNCH_FILE;
      else process.env.DOCBANK_TEST_LAUNCH_FILE = priorLaunchFile;
    }
  }
});
