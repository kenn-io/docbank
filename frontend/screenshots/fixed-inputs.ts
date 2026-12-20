import { test as base, type BrowserContext, type Locator, type Page } from "@playwright/test";
import { mkdir, mkdtemp } from "node:fs/promises";
import path from "node:path";

export {
  chromium,
  expect,
  type Locator,
  type Page,
  type Route,
  type TestInfo,
} from "@playwright/test";

const created = new Map<string, number>();
let currentFile: string | undefined;

// A spec may start the daemon in beforeAll, create several contexts, or restart
// the daemon. All of them need the same origin for leases and client expiry.
export function captureNow(): number {
  const epoch = process.env.DOCBANK_FIXED_EPOCH;
  if (!epoch) return Date.now();
  const file = base.info().file;
  if (currentFile !== file) {
    currentFile = file;
    process.env.DOCBANK_SCREENSHOT_START = new Date().toISOString();
  }
  return Date.parse(epoch) + (Date.now() - Date.parse(process.env.DOCBANK_SCREENSHOT_START!));
}

export async function prepareContext(context: BrowserContext) {
  if (process.env.DOCBANK_FIXED_EPOCH) await context.clock.install({ time: captureNow() });
}

export const test = base.extend({
  context: async ({ context }, use) => {
    await prepareContext(context);
    await use(context);
  },
});

// Only disposable documentation captures use predictable names. Never remove
// an existing workspace: it may still belong to a retained preview or daemon.
export async function fixedTempDir(prefix: string): Promise<string> {
  if (!process.env.DOCBANK_FIXED_EPOCH) return mkdtemp(prefix);
  captureNow();
  const count = (created.get(prefix) ?? 0) + 1;
  created.set(prefix, count);
  const directory = prefix + String(count);
  await mkdir(path.dirname(directory), { recursive: true, mode: 0o700 });
  await mkdir(directory, { mode: 0o700 });
  return directory;
}

export async function screenshot(
  target: Page | Locator,
  options: NonNullable<Parameters<Page["screenshot"]>[0]>,
  hover?: Locator,
) {
  const page = "page" in target ? target.page() : target;
  if (hover) await hover.hover();
  else await page.mouse.move(0, 0);
  await page.evaluate(async () => {
    await document.fonts.ready;
    await new Promise<void>((resolve) =>
      requestAnimationFrame(() => requestAnimationFrame(() => resolve())),
    );
  });
  return target.screenshot({
    ...options,
    animations: "disabled",
    caret: "hide",
    style:
      "* { scroll-behavior: auto !important; transition: none !important; } :focus { outline: none !important; }",
  });
}

// The mailbox, snapshot and export clients choose their own operation IDs.
export async function seedOperationIDs(page: Page) {
  if (!process.env.DOCBANK_FIXED_EPOCH) return;
  await page.addInitScript(() => {
    // Recovery proofs navigate and reload the same tab between actions.
    crypto.randomUUID = () => {
      const next = Number(sessionStorage.getItem("screenshot-operation") ?? 0) + 1;
      sessionStorage.setItem("screenshot-operation", String(next));
      return `00000000-0000-4000-8000-${String(next).padStart(12, "0")}`;
    };
  });
}
