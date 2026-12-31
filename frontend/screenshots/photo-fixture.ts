import { expect, type Locator, type Page } from "./fixed-inputs";
import { execFile } from "node:child_process";
import { rm } from "node:fs/promises";
import path from "node:path";
import { promisify } from "node:util";
import { fileURLToPath } from "node:url";

const exec = promisify(execFile);
export const repository = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "../..");

export function photoFixture(workspace: string, binaryOverride?: string) {
  const binary =
    binaryOverride ??
    process.env.DOCBANK_SCREENSHOT_BINARY ??
    path.join(repository, "bin", process.platform === "win32" ? "docbank.exe" : "docbank");
  const vault = path.join(workspace, "vault");
  const env: NodeJS.ProcessEnv = {
    ...process.env,
    DOCBANK_HOME: vault,
    DOCBANK_LOCK_DIR: path.join(workspace, "locks"),
    DOCBANK_TELEMETRY_ENABLED: "0",
    KENN_NO_PROMO: "1",
  };
  const run = async (...args: string[]) => {
    const result = await exec(binary, args, { cwd: repository, env, timeout: 60_000 });
    // A resumed import must not allocate IDs used by the first daemon.
    if (args[0] === "daemon" && args[1] === "stop" && env.DOCBANK_SCREENSHOT_SEED)
      env.DOCBANK_SCREENSHOT_SEED += "-restart";
    return result.stdout.trim();
  };
  const seed = (count = 10_000, ...flags: string[]) =>
    exec(
      "go",
      [
        "run",
        "-tags",
        "fts5 screenshots",
        "./frontend/screenshots/photos-fixture.go",
        ...flags,
        vault,
        String(count),
      ],
      {
        cwd: repository,
        env: { ...env, DOCBANK_SCREENSHOT_SEED: process.env.DOCBANK_SCREENSHOT_SEED && "photos" },
        timeout: 480_000,
      },
    );
  const dispose = async () => {
    try {
      await run("daemon", "stop");
    } finally {
      await rm(workspace, { recursive: true, force: true });
    }
  };
  return { run, seed, dispose };
}

/** Waits until every preview has downloaded and every image on the page has loaded. */
export async function waitForImages(page: Page) {
  // A preview has no img element until its download ends.
  await expect(page.getByText(/^Loading (preview|cover…)$/)).toHaveCount(0, { timeout: 60_000 });
  await expect
    .poll(() => page.evaluate(() => [...document.images].every((image) => image.complete)))
    .toBe(true);
}

// A grid thumbnail can appear before the larger fit preview is ready.
export async function waitForPreviews(images: Locator) {
  await expect
    .poll(() =>
      images.evaluateAll((elements) =>
        elements.every((image) => (image as HTMLImageElement).naturalWidth > 512),
      ),
    )
    .toBe(true);
}

export async function withPhotoAPI<T>(url: URL, run: () => Promise<T>): Promise<T> {
  const fetcher = globalThis.fetch;
  try {
    globalThis.fetch = (input, init) => {
      const address = new URL(String(input), url.origin);
      const headers = new Headers(init?.headers);
      headers.set("Host", address.host);
      address.hostname = "127.0.0.1";
      return fetcher(address, { ...init, headers });
    };
    return await run();
  } finally {
    globalThis.fetch = fetcher;
  }
}
