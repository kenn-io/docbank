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
  const secondSource = path.join(workspace, "second-source");
  const unwatchedSource = path.join(workspace, "unwatched-source");
  const launchFile = path.join(workspace, "launch");
  const bin = path.join(workspace, "bin");
  const priorPath = process.env.PATH;
  const priorLaunchFile = process.env.DOCBANK_TEST_LAUNCH_FILE;
  let helperPID = 0;
  await Promise.all(
    [source, secondSource, unwatchedSource].map((folder) => mkdir(folder, { recursive: true })),
  );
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
    await page.getByLabel("Source").fill(source);
    await page.getByRole("combobox", { name: "Add tag" }).fill("Receipts");
    await page.getByRole("option", { name: "Create “Receipts”" }).click();
    await expect(page.getByRole("button", { name: "Remove Receipts" })).toBeVisible();
    await page.getByRole("button", { name: "Save", exact: true }).click();
    await page.getByRole("button", { name: "Add folder" }).click();
    await page.getByLabel("Name").fill("second");
    await page.getByLabel("Source").fill(secondSource);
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
    await Promise.all([
      writeFile(path.join(source, "report.txt"), "Synthetic report\n"),
      writeFile(path.join(secondSource, "second.txt"), "Second report\n"),
      writeFile(path.join(unwatchedSource, "unwatched.txt"), "Unwatched report\n"),
    ]);
    await expect
      .poll(() => fixture.run("document", "stat", "/report.txt", "--json").catch(() => ""), {
        timeout: 90_000,
      })
      .toContain('"name":"report.txt"');
    await expect
      .poll(() => fixture.run("document", "stat", "/second.txt", "--json").catch(() => ""), {
        timeout: 90_000,
      })
      .toContain('"name":"second.txt"');
    await expect(fixture.run("document", "stat", "/unwatched.txt", "--json")).rejects.toThrow();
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
