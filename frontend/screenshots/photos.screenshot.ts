import { revokeWebSession } from "../src/generated/docbank.js";
import { expect, test, type Page, type Route } from "@playwright/test";
import { execFile } from "node:child_process";
import { mkdir, mkdtemp, rm, writeFile } from "node:fs/promises";
import path from "node:path";
import { promisify } from "node:util";
import { listPhotoAssets } from "../src/generated/docbank.js";
import { output, withPhotoFixture } from "./photo-workspace-fixture.js";
import { photoFixture, repository, withPhotoAPI } from "./photo-fixture.js";

const exec = promisify(execFile);
const binary =
  process.env.DOCBANK_SCREENSHOT_BINARY ??
  path.join(repository, "bin", process.platform === "win32" ? "docbank.exe" : "docbank");

test.skip(!output, "DOCBANK_PHOTOS_SCREENSHOT_DIR enables synthetic photo proof");

test("paging keeps the bottom of the photo grid stable while loading", async ({ page }) => {
  await withPhotoFixture(300, "paging", async (run) => {
    let release!: () => void;
    let entered!: () => void;
    const pending = new Promise<void>((resolve) => (entered = resolve));
    const hold = new Promise<void>((resolve) => (release = resolve));
    await page.route("**/api/v1/photos/assets/query", async (route) => {
      if (route.request().postDataJSON().cursor) {
        entered();
        await hold;
      }
      await route.continue();
    });
    try {
      const url = new URL(await run("web", "--no-browser"));
      url.pathname = "/photos";
      await page.goto(url.href);
      await expect(page.getByRole("button", { name: "Load more", exact: true })).toBeVisible();
      const scroll = page.getByTestId("photo-scroll");
      const before = await scroll.evaluate((element) => {
        element.scrollTop = element.scrollHeight;
        return { top: element.scrollTop, height: element.clientHeight };
      });
      expect(before.top).toBeGreaterThan(0);
      await pending;
      await expect(page.getByText("Loading photos…", { exact: true })).toBeVisible();
      expect(
        await scroll.evaluate((element) => ({
          top: element.scrollTop,
          height: element.clientHeight,
        })),
      ).toEqual(before);
    } finally {
      release();
      await page.unrouteAll({ behavior: "wait" });
    }
    await expect(page.getByText("Loading photos…", { exact: true })).toHaveCount(0);
    await expect(page.getByRole("button", { name: "Load more", exact: true })).toHaveCount(0);
  });
});

test("photo inspector keeps Apply reachable at 400×480", async ({ page }) => {
  test.setTimeout(300_000);
  const workspace = await mkdtemp(path.join(repository, ".superpowers", "metadata-search-proof-"));
  const fixture = photoFixture(workspace);
  try {
    await fixture.seed(12, "-pair");
    const url = new URL(await fixture.run("web", "--no-browser"));
    url.pathname = "/photos";
    await page.goto(url.href);
    await page.getByRole("searchbox", { name: "Search photos", exact: true }).fill("Synthetic");
    await page.getByRole("searchbox", { name: "Search photos", exact: true }).press("Enter");
    await page
      .getByRole("button", { name: "Select Synthetic-photo-00001.jpg", exact: true })
      .click();
    await page.getByRole("button", { name: "Select loaded photos", exact: true }).click();
    await page.getByRole("button", { name: "Select all 12 photos", exact: true }).click();
    // Selecting photos shows their metadata; the Metadata button would hide it.
    const inspector = page.getByRole("region", { name: "Photo metadata" });
    await expect(inspector).toBeVisible();
    await mkdir(output!, { recursive: true });
    await page.setViewportSize({ width: 400, height: 480 });
    const panel = page.locator(".grid-inspector");
    await expect
      .poll(() =>
        panel.evaluate(
          (element) => element.scrollHeight > element.clientHeight && element.clientHeight > 0,
        ),
      )
      .toBe(true);
    const apply = inspector.getByRole("button", { name: "Apply", exact: true });
    await apply.scrollIntoViewIfNeeded();
    expect(
      await apply.evaluate((element) => {
        const button = element.getBoundingClientRect(),
          panel = element.closest(".grid-inspector")!.getBoundingClientRect();
        return (
          button.top >= panel.top && button.bottom <= panel.bottom && button.bottom <= innerHeight
        );
      }),
    ).toBe(true);
    await page.screenshot({
      path: path.join(output!, "web-photo-inspector-400x480-apply.png"),
      animations: "disabled",
    });
    await panel.evaluate((element) => {
      element.scrollTop = 0;
      element.scrollIntoView({ block: "start" });
    });
    await expect(inspector.getByRole("combobox", { name: /^Rating:/ })).toBeInViewport();
    await expect(inspector.getByRole("combobox", { name: /^Flag:/ })).toBeInViewport();
    for (const theme of ["light", "dark"]) {
      await page.evaluate((value) => {
        localStorage.setItem("docbank-theme", value);
        document.documentElement.classList.toggle("dark", value === "dark");
      }, theme);
      await page.screenshot({
        path: path.join(output!, `web-photo-inspector-400x480-${theme}.png`),
        animations: "disabled",
      });
    }
  } finally {
    await fixture.dispose();
  }
});

test("Hidden photos lock, unlock, unhide, expire, and discard previews", async ({ page }) => {
  test.setTimeout(480_000);
  page.setDefaultTimeout(15_000);
  await page.setViewportSize({ width: 1440, height: 720 });
  await withPhotoFixture(12, "hidden", async (run) => {
    const webURL = new URL(await run("web", "--no-browser"));
    webURL.pathname = "/photos/hidden";
    await page.goto(webURL.href);
    await page.getByLabel("Passcode", { exact: true }).fill("synthetic-passcode");
    await page.getByRole("button", { name: "Set passcode", exact: true }).click();
    await expect(page.getByText(/Locks in/)).toBeVisible();
    await page.getByRole("button", { name: "Library", exact: true }).click();
    await expect(page.locator("[data-asset]")).toHaveCount(12);
    await expect(page.locator("[data-asset] img").first()).toBeVisible();
    const id = (await page.locator("[data-asset]").first().getAttribute("data-asset"))!;
    let releaseHide!: () => void;
    let enteredHide!: () => void;
    const hidePending = new Promise<void>((resolve) => (enteredHide = resolve));
    const hideHold = new Promise<void>((resolve) => (releaseHide = resolve));
    await page.route(
      `**/api/v1/photos/assets/${id}/hide`,
      async (route) => {
        enteredHide();
        await hideHold;
        await route.continue();
      },
      { times: 1 },
    );
    await page
      .locator(`[data-asset="${id}"]`)
      .getByRole("button", { name: /^Select / })
      .click({ button: "right" });
    await page.getByRole("menuitem", { name: "Hide", exact: true }).click();
    await hidePending;
    await page.getByRole("button", { name: "Hidden", exact: true }).click();
    await expect(page.getByText(/Locks in/)).toHaveCount(0);
    await expect(page.locator("[data-asset]")).toHaveCount(0);
    releaseHide();
    await expect(page.getByText(/Locks in/)).toBeVisible();
    await expect(page.locator(`[data-asset="${id}"] img`)).toBeVisible();
    await page.getByRole("button", { name: "Library", exact: true }).click();
    await expect(page.locator(`[data-asset="${id}"]`)).toHaveCount(0);
    await expect(page.locator("[data-asset]")).toHaveCount(11);
    await expect(page.locator("[data-asset] img").first()).toBeVisible();
    await page.getByRole("button", { name: "Hidden", exact: true }).click();
    await expect(page.locator(`[data-asset="${id}"] img`)).toBeVisible();
    const filters = page.getByRole("button", { name: "Filters", exact: true });
    await filters.click();
    await expect(page.getByRole("group", { name: "Year facet" }).getByRole("button")).toHaveCount(
      1,
    );
    await page.screenshot({
      path: path.join(output!, "web-photos-hidden-year.png"),
      animations: "disabled",
    });
    await filters.click();
    await page.route("**/api/v1/photos/hidden", (route) => route.abort("failed"), { times: 1 });
    await expect(page.getByRole("button", { name: "Retry", exact: true })).toBeVisible({
      timeout: 6000,
    });
    await expect(page.locator("[data-asset]")).toHaveCount(0);
    await expect(page.locator(`[data-asset="${id}"] img`)).toBeVisible({ timeout: 6000 });
    await expect(page.getByRole("button", { name: "Retry", exact: true })).toHaveCount(0);
    const leave = async () =>
      page.evaluate(() => {
        Object.defineProperty(document, "visibilityState", { configurable: true, value: "hidden" });
        document.dispatchEvent(new Event("visibilitychange"));
      });
    const returnToPage = async () =>
      page.evaluate(() => {
        Object.defineProperty(document, "visibilityState", {
          configurable: true,
          value: "visible",
        });
        document.dispatchEvent(new Event("visibilitychange"));
      });
    const locked = page.waitForResponse(
      (response) => response.url().endsWith("/photos/hidden/lock") && response.ok(),
    );
    await leave();
    await expect(page.locator("[data-asset]")).toHaveCount(0);
    await locked;
    await returnToPage();
    await expect(page.getByRole("button", { name: "Unlock", exact: true })).toBeVisible();
    await expect(page.locator("[data-asset]")).toHaveCount(0);
    await expect(page.getByLabel("Passcode", { exact: true })).toBeEnabled();
    for (const theme of ["light", "dark"]) {
      await page.evaluate((value) => {
        localStorage.setItem("docbank-theme", value);
        document.documentElement.classList.toggle("dark", value === "dark");
      }, theme);
      await page.screenshot({
        path: path.join(output!, `web-hidden-locked-${theme}.png`),
        animations: "disabled",
      });
    }
    await page.getByLabel("Passcode", { exact: true }).fill("synthetic-passcode");
    await page.getByRole("button", { name: "Unlock", exact: true }).click();
    await expect(page.locator(`[data-asset="${id}"] img`)).toBeVisible();
    for (const theme of ["light", "dark"]) {
      await page.evaluate((value) => {
        localStorage.setItem("docbank-theme", value);
        document.documentElement.classList.toggle("dark", value === "dark");
      }, theme);
      await page.screenshot({
        path: path.join(output!, `web-hidden-unlocked-${theme}.png`),
        animations: "disabled",
      });
    }
    await page.route("**/photos/hidden/lock", (route) => route.abort("failed"), { times: 1 });
    await leave();
    await expect(page.getByRole("button", { name: "Retry lock", exact: true })).toBeVisible();
    await returnToPage();
    await expect(page.locator("[data-asset]")).toHaveCount(0);
    await expect(page.getByLabel("Passcode", { exact: true })).toHaveCount(0);
    await page.screenshot({
      path: path.join(output!, "web-hidden-lock-failure-dark.png"),
      animations: "disabled",
    });
    await page.getByRole("button", { name: "Retry lock", exact: true }).click();
    await expect(page.getByRole("button", { name: "Retry lock", exact: true })).toHaveCount(0);
    await expect(page.getByRole("button", { name: "Unlock", exact: true })).toBeVisible({
      timeout: 5000,
    });
    await page.getByLabel("Passcode", { exact: true }).fill("synthetic-passcode");
    await page.getByRole("button", { name: "Unlock", exact: true }).click();
    await expect(page.locator(`[data-asset="${id}"] img`)).toBeVisible();
    await page.route(
      `**/api/v1/photos/assets/${id}/unhide`,
      (route) =>
        route.fulfill({
          status: 412,
          contentType: "application/problem+json",
          body: JSON.stringify({
            detail: "Synthetic stale photo revision",
            code: "stale_revision",
          }),
        }),
      { times: 1 },
    );
    await page
      .locator(`[data-asset="${id}"]`)
      .getByRole("button", { name: /^Actions for / })
      .click();
    await page.getByRole("menuitem", { name: "Unhide", exact: true }).click();
    const unhideFailure = page
      .getByRole("alert")
      .getByText("1 photo failed: Synthetic stale photo revision", { exact: true });
    await expect(unhideFailure).toBeVisible();
    await expect(page.locator(`[data-asset="${id}"] img`)).toBeVisible();
    await page.waitForResponse(
      (response) =>
        response.url().endsWith("/api/v1/photos/hidden") && response.request().method() === "GET",
    );
    await expect(unhideFailure).toBeVisible();
    await expect(page.locator(`[data-asset="${id}"] img`)).toBeVisible();
    await page.getByRole("button", { name: "More photo actions", exact: true }).click();
    await expect(
      page.getByRole("menuitem", { name: "Refresh previews", exact: true }),
    ).toBeEnabled();
    await page.keyboard.press("Escape");
    await page.screenshot({
      path: path.join(output!, "web-hidden-unhide-failure-dark.png"),
      animations: "disabled",
    });
    await page
      .locator(`[data-asset="${id}"]`)
      .getByRole("button", { name: /^Actions for / })
      .click();
    await page.getByRole("menuitem", { name: "Unhide", exact: true }).click();
    await expect(page.getByRole("alert")).toHaveCount(0);
    await expect(page.locator(`[data-asset="${id}"]`)).toHaveCount(0);
    await page.getByRole("button", { name: "Library", exact: true }).click();
    await expect(page.locator(`[data-asset="${id}"] img`)).toBeVisible();
    await page
      .locator(`[data-asset="${id}"]`)
      .getByRole("button", { name: /^Actions for / })
      .click();
    await page.getByRole("menuitem", { name: "Hide", exact: true }).click();
    await page.getByRole("button", { name: "Hidden", exact: true }).click();
    await expect(page.locator(`[data-asset="${id}"] img`)).toBeVisible();
    await run("photos", "hidden", "lock");
    await expect(page.getByRole("button", { name: "Unlock", exact: true })).toBeVisible({
      timeout: 5000,
    });
    await expect(page.locator("[data-asset]")).toHaveCount(0);
    await page.getByLabel("Passcode", { exact: true }).fill("synthetic-passcode");
    await page.getByRole("button", { name: "Unlock", exact: true }).click();
    await expect(page.locator(`[data-asset="${id}"] img`)).toBeVisible();
    await page.clock.install();
    await page.clock.fastForward(301_000);
    await expect(page.getByRole("button", { name: "Unlock", exact: true })).toBeVisible();
    await expect(page.locator("[data-asset]")).toHaveCount(0);
    await page.clock.setSystemTime(Date.now());
    await page.getByLabel("Passcode", { exact: true }).fill("synthetic-passcode");
    await page.getByRole("button", { name: "Unlock", exact: true }).click();
    await expect(page.locator(`[data-asset="${id}"] img`)).toBeVisible();
    const tab = await page.context().newPage();
    await tab.goto(webURL.href);
    await expect(tab.locator(`[data-asset="${id}"] img`)).toBeVisible();
    await tab.getByRole("button", { name: "Lock", exact: true }).click();
    await expect(page.getByRole("button", { name: "Unlock", exact: true })).toBeVisible();
    await expect(page.locator("[data-asset]")).toHaveCount(0);
    await tab.close();
    const token = new URLSearchParams(webURL.hash.slice(1)).get("web_session")!;
    await withPhotoAPI(webURL, () => revokeWebSession(undefined, { session: token }));
    await expect(page.getByText("The browser session expired or was rejected.")).toBeVisible({
      timeout: 6000,
    });
    await expect(page.locator("[data-asset]")).toHaveCount(0);
  });
});

test("timeline keeps a six-digit year count inside its rail", async ({ page }) => {
  await withPhotoFixture(
    12,
    "rail-count",
    async (run) => {
      // Seeding six figures of photos takes about half an hour, so only the reported count is large.
      await page.route("**/api/v1/photos/assets/timeline", async (route) => {
        const url = new URL(route.request().url());
        const host = url.host;
        url.hostname = "127.0.0.1";
        const response = await route.fetch({
          url: url.href,
          headers: { ...(await route.request().allHeaders()), host },
        });
        const body = await response.json();
        const [facet] = body.facets;
        facet.values = [{ ...facet.values[0], count: 123_456 }];
        facet.total = 123_456 + facet.missing;
        await route.fulfill({ response, json: body });
      });
      const url = new URL(await run("web", "--no-browser"));
      url.pathname = "/photos";
      await page.goto(url.href);
      const year = page.getByRole("button", { name: "2022, 123,456 photos", exact: true });
      await expect(year).toBeVisible();
      await page.evaluate(() => document.fonts.ready);
      await page.screenshot({
        path: path.join(output!, "rail-count-1440.png"),
        animations: "disabled",
      });
      expect(
        await year.evaluate((element) => {
          const rail = element.closest(".rail")!.getBoundingClientRect();
          return [...element.children].every((child) => {
            const text = document.createRange();
            text.selectNodeContents(child);
            const bounds = text.getBoundingClientRect();
            return bounds.left >= rail.left && bounds.right <= rail.right;
          });
        }),
      ).toBe(true);
    },
    false,
    ["--single-year"],
  );
});

test("timeline scrolls to an unloaded year without filtering", async ({ page }) => {
  test.setTimeout(600_000);
  await withPhotoFixture(10000, "timeline", async (run) => {
    const url = new URL(await run("web", "--no-browser"));
    url.pathname = "/photos";
    await page.goto(url.href);
    const rail = page.getByRole("navigation", { name: "Timeline" });
    await expect(rail.getByRole("button", { name: /^2018, / })).toBeVisible();
    expect(await page.locator('[data-month^="2018"]').count()).toBe(0);
    await page.getByTestId("photo-scroll").evaluate((element) => (element.scrollTop = 2000));
    // Hold the jump's first page so the wheel arrives while the jump is pending.
    let holding!: () => void;
    const held = new Promise<void>((resolve) => (holding = resolve));
    let release!: () => void;
    const gate = new Promise<void>((resolve) => (release = resolve));
    let gated = false;
    await page.route("**/api/v1/photos/assets/query", async (route) => {
      const request = route.request().postDataJSON();
      if (!gated && request.jump_month && !request.facets?.length) {
        gated = true;
        holding();
        await gate;
      }
      await route.continue();
    });
    const scroller = page.getByTestId("photo-scroll");
    const gridHeight = async () => (await scroller.boundingBox())!.height;
    const chosen = rail.locator(".rail-group.open .rail-year", { hasText: "2018" });
    await rail.getByRole("button", { name: /^2018, / }).click();
    await held;
    // The chosen year opens at once, while the top photo's month stays marked.
    await expect(chosen).toHaveCount(1);
    await expect(rail.locator("[aria-current]")).toHaveCount(1);
    // Wheeling the grid takes the scroll over, which ends the pending jump.
    await page.getByTestId("photo-scroll").hover({ position: { x: 300, y: 300 } });
    await page.mouse.wheel(0, 400);
    await expect(chosen).toHaveCount(0);
    release();
    expect(await page.locator('[data-month^="2018"]').count()).toBe(0);
    await rail.getByRole("button", { name: /^2018, / }).click();
    await expect(page.locator('[data-month^="2018"]').first()).toBeInViewport({ timeout: 90_000 });
    await expect(chosen).toHaveCount(1);
    await expect(rail.locator(".rail-month.active")).toBeVisible();
    await expect(page.locator(".toolbar-actions > span[title]")).toHaveText("10,000 photos");
    // The skipped-photos notice floats over the grid, so the grid keeps its height and a screen of
    // scrolling still covers a screen of photos.
    const notice = page.getByText("Newer photos are skipped.");
    await expect(notice).toBeVisible();
    const withNotice = await gridHeight();
    await page.locator(".photo-skipped").evaluate((element) => element.setAttribute("hidden", ""));
    expect(await gridHeight()).toBe(withNotice);
    await page.locator(".photo-skipped").evaluate((element) => element.removeAttribute("hidden"));
    const results = (await page.locator(".photo-results").boundingBox())!;
    const floating = (await notice.boundingBox())!;
    expect(floating.y).toBeGreaterThanOrEqual(results.y);
    expect(floating.y + floating.height).toBeLessThanOrEqual(results.y + results.height);
    for (const theme of ["light", "dark"]) {
      await page.evaluate(
        (value) => document.documentElement.classList.toggle("dark", value === "dark"),
        theme,
      );
      await page.screenshot({
        path: path.join(output!, `web-timeline-${theme}.png`),
        animations: "disabled",
      });
    }
  });
});

test("closing a photo from the sidebar, then choosing a month, scrolls without filtering", async ({
  page,
}) => {
  test.setTimeout(900_000);
  await withPhotoFixture(10000, "timeline", async (run) => {
    const url = new URL(await run("web", "--no-browser"));
    url.pathname = "/photos";
    await page.goto(url.href);
    const count = page.locator(".toolbar-actions > span[title]");
    const scroll = page.getByTestId("photo-scroll");
    const sidebar = page.getByRole("navigation", { name: "Docbank navigation" });
    // Below 640px the sidebar is a drawer.
    const entry = async (scope: string) => {
      if (page.viewportSize()!.width < 640)
        await page.getByRole("button", { name: "Open navigation", exact: true }).click();
      await sidebar.getByRole("button", { name: new RegExp(`^${scope}`) }).click();
    };
    for (const [width, year] of [
      [1440, "2019"],
      [400, "2018"],
    ] as const) {
      await page.setViewportSize({ width, height: 960 });
      // Library opens by Captured. Albums require choosing Captured before a date.
      for (const scope of ["Library", "Paris walks"]) {
        await entry(scope);
        await expect(page.getByRole("heading", { name: scope, exact: true })).toBeVisible();
        await expect(scroll.locator("img").first()).toBeVisible();
        if (width < 640 && scope === "Library") {
          await expectToolbarContained(page);
        }
        const total = await count.textContent();
        const sort = page.getByRole("combobox", { name: /^Sort photos/ });
        if (scope === "Paris walks") {
          await expect(sort).toContainText("Added");
          await expect(page.getByText("Sort by Captured, newest first.")).toBeVisible();
          if (width >= 640) {
            const rail = page.getByRole("navigation", { name: "Timeline" });
            await expect(
              rail.getByRole("button", { name: new RegExp(`^${year}, `) }),
            ).toBeDisabled();
          } else {
            await expect(page.getByRole("combobox", { name: /^Jump to date/ })).toBeDisabled();
          }
          await page.evaluate(() => document.fonts.ready);
          await page.screenshot({
            path: path.join(output!, `web-timeline-album-added-${width}.png`),
            animations: "disabled",
          });
          await sort.click();
          await page.getByRole("option", { name: "Captured", exact: true }).click();
          await expect(sort).toContainText("Captured");
          await expect(page.getByText("Sort by Captured, newest first.")).toHaveCount(0);
        }
        await scroll.locator("[data-asset] .photo-image").first().dblclick();
        await expect(page.getByRole("dialog", { name: /^Photo viewer/ })).toBeVisible();
        await entry(scope);
        await expect(page.getByRole("dialog", { name: /^Photo viewer/ })).toHaveCount(0);
        if (width >= 640) {
          const rail = page.getByRole("navigation", { name: "Timeline" });
          await rail.getByRole("button", { name: new RegExp(`^${year}, `) }).click();
          // The top photo's year stays open too, so pick a month of the chosen year.
          await rail
            .getByRole("button", { name: new RegExp(`^\\w+ ${year}, `) })
            .first()
            .click();
        } else {
          await page.getByRole("combobox", { name: /^Jump to date/ }).click();
          await page.getByRole("option", { name: new RegExp(`^${year} · `) }).click();
        }
        await expect(page.locator(`[data-month^="${year}"]`).first()).toBeInViewport({
          timeout: 120_000,
        });
        await expect(count).toHaveText(total!);
        if (scope === "Paris walks") await expect(sort).toContainText("Captured");
        await expect(scroll.locator("img").first()).toBeVisible();
        await waitForPhotoRequests(page);
        await page.evaluate(() => document.fonts.ready);
        await page.screenshot({
          path: path.join(
            output!,
            `web-timeline-sidebar-${scope === "Library" ? "library" : "album"}-${width}.png`,
          ),
          animations: "disabled",
        });
      }
    }
  });
});

test("a jump to the oldest year of 50,000 photos pages there and is timed", async ({ page }) => {
  test.setTimeout(900_000);
  await withPhotoFixture(50000, "timeline", async (run) => {
    const url = new URL(await run("web", "--no-browser"));
    url.pathname = "/photos";
    await page.goto(url.href);
    const rail = page.getByRole("navigation", { name: "Timeline" });
    await expect(rail.locator(".rail-year").last()).toBeVisible({ timeout: 60_000 });
    const oldest = rail.locator(".rail-year").last();
    const year = (await oldest.getAttribute("aria-label"))!.split(",")[0]!;
    let requests = 0;
    page.on("request", (request) => {
      if (request.url().endsWith("/api/v1/photos/assets/query")) requests++;
    });
    const started = Date.now();
    await oldest.click();
    await expect(page.locator(`[data-month^="${year}"]`).first()).toBeInViewport({
      timeout: 600_000,
    });
    const seconds = (Date.now() - started) / 1000;
    console.log(`jump to ${year} of 50,000 photos: ${seconds.toFixed(1)}s, ${requests} pages`);
    expect(requests).toBe(1);
    await expect(page.getByText("Newer photos are skipped.")).toBeVisible();
    await expect(page.locator(".toolbar-actions > span[title]")).toHaveText("50,000 photos");
  });
});

test("10,000 photos stay windowed, retain previews and selection, and remember density", async ({
  page,
}) => {
  test.setTimeout(900_000);
  const workspace =
    process.env.DOCBANK_PHOTO_PROOF_WORKSPACE ??
    (await mkdtemp(path.join(repository, ".superpowers", "photos-proof-")));
  const { run, seed, dispose } = photoFixture(workspace);
  const requests = new Map<string, number>();
  let listings = 0;
  const loadedAssets = new Set<string>();
  let interrupted = false;
  let retried = false;
  page.on("response", async (response) => {
    if (!response.url().endsWith("/photos/assets/query") || !response.ok()) return;
    const request = response.request().postDataJSON();
    // A read filtered to one asset looks up that photo and isn't the grid's listing.
    if (request.facets?.length || request.query.filters?.asset_ids) return;
    const body = await response.json();
    if (!request.cursor) loadedAssets.clear();
    for (const item of body.items ?? []) loadedAssets.add(item.asset_id);
  });
  page.on("request", (request) => {
    if (request.url().includes("/photos/assets/query")) listings++;
    if (request.url().includes("/previews/"))
      requests.set(request.url(), (requests.get(request.url()) ?? 0) + 1);
  });
  try {
    await page.addInitScript(() => {
      const active = new Set<string>();
      Object.assign(window, { photoActiveURLs: active });
      const create = URL.createObjectURL.bind(URL);
      const revoke = URL.revokeObjectURL.bind(URL);
      URL.createObjectURL = (blob) => {
        const url = create(blob);
        active.add(url);
        return url;
      };
      URL.revokeObjectURL = (url) => {
        active.delete(url);
        revoke(url);
      };
    });
    if (!process.env.DOCBANK_PHOTO_PROOF_WORKSPACE) await seed();
    const webURL = new URL(await run("web", "--no-browser"));
    webURL.pathname = "/photos";
    let releaseTransition!: () => void;
    let enteredTransition!: () => void;
    const transitionPending = new Promise<void>((resolve) => (enteredTransition = resolve));
    const transitionHold = new Promise<void>((resolve) => (releaseTransition = resolve));
    // Smaller pages make the transition check observable; later steps use the default size.
    const smallPages = async (route: Route) => {
      const body = route.request().postDataJSON();
      if (body.facets?.length) {
        await route.continue();
        return;
      }
      body.page_size = 100;
      const url = new URL(route.request().url());
      const host = url.host;
      url.hostname = "127.0.0.1";
      const response = await route.fetch({
        url: url.href,
        headers: { ...(await route.request().allHeaders()), host },
        postData: JSON.stringify(body),
      });
      if (body.cursor) {
        enteredTransition();
        await transitionHold;
      }
      await route.fulfill({ response });
    };
    await page.route("**/api/v1/photos/assets/query", smallPages);
    await silencePhotoEvents(page);
    await page.goto(webURL.href);
    await expect(page.getByText("10,000 photos", { exact: true })).toBeVisible();
    await expect(
      page.getByRole("navigation", { name: "Timeline" }).getByRole("button", { name: /^2026, / }),
    ).toBeVisible();
    await page.getByRole("button", { name: "Load more", exact: true }).click();
    await transitionPending;
    const transitionScroll = page.getByTestId("photo-scroll");
    await transitionScroll.evaluate((element) => (element.scrollTop = 500));
    await page.evaluate(
      () => new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve))),
    );
    const transitionAnchor = await transitionScroll.evaluate((element) => {
      const top = element.getBoundingClientRect().top;
      const cell = [...element.querySelectorAll<HTMLElement>("[data-asset]")].find(
        (item) => item.getBoundingClientRect().bottom > top + 56,
      )!;
      return { id: cell.dataset.asset!, offset: cell.getBoundingClientRect().top - top };
    });
    const transitionHeight = await transitionScroll
      .locator(".grid")
      .evaluate((element) => element.getBoundingClientRect().height);
    releaseTransition();
    await expect
      .poll(() =>
        transitionScroll
          .locator(".grid")
          .evaluate((element) => element.getBoundingClientRect().height),
      )
      .toBeGreaterThan(transitionHeight);
    await expect(page.getByText("Loading photos…", { exact: true })).toHaveCount(0);
    await page.evaluate(
      () => new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve))),
    );
    expect(
      await page
        .locator(`[data-asset="${transitionAnchor.id}"]`)
        .evaluate(
          (element) =>
            element.getBoundingClientRect().top -
            element.closest(".photo-scroll")!.getBoundingClientRect().top,
        ),
    ).toBeCloseTo(transitionAnchor.offset, 0);
    await page.unroute("**/api/v1/photos/assets/query", smallPages);
    await page.goto("about:blank");
    await page.goto(webURL.href);
    await expect(page.getByRole("main", { name: "Photo library" })).toBeVisible();
    await expect(page.getByText(/10,000 photos/)).toBeVisible();
    const scroll = page.getByTestId("photo-scroll");
    await expect(scroll.locator("img").first()).toBeVisible();
    await expect(
      page.getByRole("navigation", { name: "Timeline" }).locator(".rail-year"),
    ).toHaveCount(9);
    const firstAsset = await page.locator("[data-asset]").first().getAttribute("data-asset");
    await page.locator("[data-asset]").first().getByRole("button").first().click();
    await page.getByRole("combobox", { name: /^Group photos/ }).click();
    await page.getByRole("option", { name: "Capture sessions", exact: true }).click();
    const requestNext = async (anchor = false) => {
      const button = page.getByRole("button", { name: "Load more", exact: true });
      await button.focus();
      await page.keyboard.press("Enter");
      await scroll.evaluate(
        (element, gap) => (element.scrollTop = element.scrollHeight - element.clientHeight - gap),
        anchor ? 400 : 0,
      );
    };
    await page.getByRole("button", { name: "Filters", exact: true }).click();
    await expect(
      page
        .getByRole("group", { name: "Camera facet" })
        .getByRole("button", { name: "Canon EOS R6, 5000 photos" }),
    ).toBeVisible();
    await page.getByRole("button", { name: "Filters", exact: true }).click();
    await expect(page.locator(".photo-facets")).toHaveCount(0);
    for (let count = 0; count < 50; count++) {
      await expect(page.getByText("Loading photos…", { exact: true })).toHaveCount(0);
      if (loadedAssets.size === 10_000) break;
      const loaded = loadedAssets.size;
      const interrupting = !interrupted && loaded >= 1750;
      if (interrupting || (!retried && loaded >= 2750)) {
        let release!: () => void;
        let entered!: () => void;
        const held = new Promise<void>((resolve) => (entered = resolve));
        const resumed = new Promise<void>((resolve) => (release = resolve));
        await page.route(
          "**/api/v1/photos/assets/query",
          async (route) => {
            const url = new URL(route.request().url());
            const host = url.host;
            url.hostname = "127.0.0.1";
            const response = await route.fetch({
              url: url.href,
              headers: { ...(await route.request().allHeaders()), host },
            });
            entered();
            await resumed;
            await route.fulfill({ response });
          },
          { times: 1 },
        );
        if (!interrupting) {
          retried = true;
          await page.route("**/api/v1/photos/assets/query", (route) => route.abort("failed"), {
            times: 1,
          });
          await requestNext(true);
          await expect(page.getByRole("button", { name: "Retry", exact: true })).toBeVisible();
          await page.getByRole("button", { name: "Retry", exact: true }).click();
        } else await requestNext(true);
        await held;
        await page.evaluate(
          () =>
            new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve))),
        );
        const anchor = await scroll.evaluate((element) => {
          const top = element.getBoundingClientRect().top;
          const cell = [...element.querySelectorAll<HTMLElement>("[data-asset]")].find(
            (item) => item.getBoundingClientRect().bottom > top + 56,
          )!;
          return { id: cell.dataset.asset!, offset: cell.getBoundingClientRect().top - top };
        });
        // Coming back from Documents reads the timeline, then a live refresh reads it again.
        let liveRefresh: Promise<unknown> | undefined;
        if (interrupting) {
          interrupted = true;
          let resumePage!: () => void;
          let requested!: () => void;
          let resumeContinuation!: () => void;
          const continued = new Promise<void>((resolve) => (resumePage = resolve));
          const pending = new Promise<void>((resolve) => (requested = resolve));
          const restored = new Promise<void>((resolve) => (resumeContinuation = resolve));
          const shownRows = new Set(loadedAssets);
          const heldRoutes: Promise<void>[] = [];
          await page.route("**/api/v1/photos/assets/query", async (route) => {
            const body = route.request().postDataJSON();
            if (body.facets?.length) {
              await route.continue();
              return;
            }
            if (!body.cursor) {
              requested();
              await continued;
            }
            const url = new URL(route.request().url());
            const host = url.host;
            url.hostname = "127.0.0.1";
            const response = await route.fetch({
              url: url.href,
              headers: { ...(await route.request().allHeaders()), host },
            });
            // The restored grid can request the interrupted page before its anchor is checked.
            const { items } = (await response.json()) as { items: { asset_id: string }[] };
            if (items.some((row) => !shownRows.has(row.asset_id))) {
              const handled = restored.then(() => route.fulfill({ response }));
              heldRoutes.push(handled);
              return handled;
            }
            await route.fulfill({ response });
          });
          await page.getByRole("button", { name: "Documents", exact: true }).click();
          release();
          let timelines = 0;
          liveRefresh = page.waitForRequest(
            (request) => request.url().endsWith("/photos/assets/timeline") && ++timelines === 2,
            { timeout: 120_000 },
          );
          await page.getByRole("button", { name: "Photos", exact: true }).click();
          await pending;
          await expect(page.getByTestId("photo-scroll")).toHaveCount(0);
          resumePage();
          await expect(page.getByTestId("photo-scroll")).toBeVisible();
          await expect
            .poll(() =>
              page
                .locator(`[data-asset="${anchor.id}"]`)
                .evaluate(
                  (element) =>
                    element.getBoundingClientRect().top -
                    element.closest(".photo-scroll")!.getBoundingClientRect().top,
                ),
            )
            .toBeCloseTo(anchor.offset, 0);
          await expect
            .poll(() => scroll.locator("img").count())
            .toBe(await page.locator("[data-asset]").count());
          resumeContinuation();
          // Removing the last route resumes paused requests, so finish the held ones first.
          await Promise.all(heldRoutes);
          await page.unroute("**/api/v1/photos/assets/query");
        }
        release();
        await page.getByRole("button", { name: "More photo actions", exact: true }).click();
        await expect(page.getByRole("menuitem", { name: "Refresh previews" })).toBeEnabled();
        await page.keyboard.press("Escape");
        const offset = await page
          .locator(`[data-asset="${anchor.id}"]`)
          .evaluate(
            (element) =>
              element.getBoundingClientRect().top -
              element.closest(".photo-scroll")!.getBoundingClientRect().top,
          );
        expect(offset).toBeCloseTo(anchor.offset, 0);
        if (interrupting) {
          await liveRefresh;
          await waitForPhotoRequests(page);
        }
        const settled = listings;
        await page.waitForTimeout(300);
        expect(listings).toBe(settled);
        if (interrupting) await requestNext();
      } else await requestNext();
      await expect.poll(() => loadedAssets.size).toBeGreaterThan(loaded);
      await page.getByRole("button", { name: "More photo actions", exact: true }).click();
      await expect(page.getByRole("menuitem", { name: "Refresh previews" })).toBeEnabled();
      await page.keyboard.press("Escape");
      expect(await page.locator("[data-asset]").count()).toBeLessThan(200);
      expect(
        await page.evaluate(
          () => (window as unknown as { photoActiveURLs: Set<string> }).photoActiveURLs.size,
        ),
      ).toBeLessThan(200);
    }
    expect(interrupted, "workspace interruption ran after loading at least 1,750 photos").toBe(
      true,
    );
    expect(retried, "failed-page retry ran after loading at least 2,750 photos").toBe(true);
    expect(loadedAssets.size).toBe(10_000);
    await expect(page.getByText("10,000 photos")).toBeVisible();
    await waitForPhotoRequests(page);
    await expect(page.getByRole("button", { name: "Load more", exact: true })).toHaveCount(0);
    await expect(
      page.getByRole("navigation", { name: "Timeline" }).getByRole("button", { name: /^2022, / }),
    ).toBeVisible();
    await page.getByRole("combobox", { name: /^Group photos/ }).click();
    await page.getByRole("option", { name: "Months", exact: true }).click();
    await scroll.evaluate((element) => (element.scrollTop = element.scrollHeight));
    await expect(page.locator(".selection-summary strong")).not.toContainText("All ");
    await page.getByRole("button", { name: "Select loaded photos", exact: true }).click();
    await expect(page.locator(".selection-summary strong")).toHaveText("10000 selected photos");
    await expect(page.getByRole("button", { name: "Clear selection", exact: true })).toBeVisible();
    await page.getByRole("button", { name: "Clear selection", exact: true }).click();
    await page
      .getByRole("navigation", { name: "Timeline" })
      .getByRole("button", { name: /^2024, / })
      .click();
    await expect
      .poll(() =>
        scroll.evaluate(
          (element) =>
            [...element.querySelectorAll("h2")].find(
              (header) =>
                header.getBoundingClientRect().top <= element.getBoundingClientRect().top + 1 &&
                header.getBoundingClientRect().bottom > element.getBoundingClientRect().top,
            )?.textContent,
        ),
      )
      .toContain("2024");
    await scroll.evaluate((element) => (element.scrollTop += 100));
    await expect
      .poll(() =>
        scroll.evaluate(
          (element) =>
            [...element.querySelectorAll("h2")].find(
              (header) =>
                header.getBoundingClientRect().top <= element.getBoundingClientRect().top + 1 &&
                header.getBoundingClientRect().bottom > element.getBoundingClientRect().top,
            )?.textContent,
        ),
      )
      .toContain("2024");
    const visibleID = await scroll.evaluate((element) => {
      const top = element.getBoundingClientRect().top + 56;
      return [...element.querySelectorAll<HTMLElement>("[data-asset]")].find(
        (cell) => cell.getBoundingClientRect().top >= top,
      )?.dataset.asset;
    });
    await page.locator(`[data-asset="${visibleID}"]`).getByRole("checkbox").check();
    const position = await scroll.evaluate((element) => element.scrollTop);
    let release!: () => void;
    let entered!: () => void;
    const delayed = new Promise<void>((resolve) => (entered = resolve));
    const hold = new Promise<void>((resolve) => (release = resolve));
    await page.route(
      "**/api/v1/photos/assets/query",
      async (route) => {
        entered();
        await hold;
        await route.continue();
      },
      { times: 1 },
    );
    await page.getByRole("button", { name: "More photo actions", exact: true }).click();
    await page.getByRole("menuitem", { name: "Refresh previews" }).click();
    await delayed;
    await page
      .getByRole("navigation", { name: "Timeline" })
      .getByRole("button", { name: /^2022, / })
      .click();
    expect(await scroll.evaluate((element) => element.scrollTop)).toBeCloseTo(position, 0);
    release();
    await expect
      .poll(() =>
        scroll.evaluate(
          (element) =>
            [...element.querySelectorAll("h2")].find(
              (header) =>
                header.getBoundingClientRect().top <= element.getBoundingClientRect().top + 1 &&
                header.getBoundingClientRect().bottom > element.getBoundingClientRect().top,
            )?.textContent,
        ),
      )
      .toContain("2022");
    const latestPosition = await scroll.evaluate((element) => element.scrollTop);
    expect(latestPosition).not.toBe(position);
    await page.getByRole("button", { name: "More photo actions", exact: true }).click();
    await expect(page.getByRole("menuitem", { name: "Refresh previews" })).toBeEnabled({
      timeout: 60_000,
    });
    await page.keyboard.press("Escape");
    expect(await scroll.evaluate((element) => element.scrollTop)).toBeCloseTo(latestPosition, 0);
    await page.getByRole("button", { name: "Clear selection", exact: true }).click();
    await scroll.evaluate((element) => (element.scrollTop = 0));
    await expect(page.locator(`[data-asset="${firstAsset}"] img`)).toBeVisible();
    await waitForPhotoRequests(page);
    const retained = await page.evaluate(async () => {
      const names = (await caches.keys()).filter((name) =>
        name.startsWith("docbank-photo-previews-"),
      );
      return (
        await Promise.all(
          names.map(async (name) => (await (await caches.open(name)).keys()).map((key) => key.url)),
        )
      ).flat();
    });
    const seen = new Map([...requests].filter(([url]) => retained.includes(url)));
    await scroll.evaluate((element) => (element.scrollTop = 15_000));
    await waitForPhotoRequests(page);
    await scroll.evaluate((element) => (element.scrollTop = 0));
    await expect(page.locator(`[data-asset="${firstAsset}"] img`)).toBeVisible();
    await waitForPhotoRequests(page);
    for (const [url, count] of seen) expect(requests.get(url)).toBe(count);
    expect(
      await page.evaluate(
        () => (window as unknown as { photoActiveURLs: Set<string> }).photoActiveURLs.size,
      ),
    ).toBeLessThan(200);
    await page.getByRole("combobox", { name: /^Grid density/ }).click();
    await page.getByRole("option", { name: "Compact", exact: true }).click();
    await page
      .getByRole("navigation", { name: "Timeline" })
      .getByRole("button", { name: /^2024, / })
      .click();
    for (const width of [1440, 400]) {
      await page.setViewportSize({ width, height: 960 });
      if (width >= 640)
        await page
          .getByRole("navigation", { name: "Timeline" })
          .getByRole("button", { name: /^2024, / })
          .click();
      else {
        await expect(page.getByRole("navigation", { name: "Timeline" })).toBeHidden();
        await page.getByRole("combobox", { name: /^Jump to date/ }).click();
        await page.getByRole("option", { name: /^2022 · / }).click();
        await expect(page.locator('[data-month^="2022"]').first()).toBeInViewport({
          timeout: 90_000,
        });
        await expect(
          page.getByRole("combobox", { name: /^Jump to date: \w+ 2022$/ }),
        ).toBeVisible();
      }
      await waitForPhotoRequests(page);
      for (const theme of ["light", "dark"]) {
        await page.evaluate((value) => {
          localStorage.setItem("docbank-theme", value);
          document.documentElement.classList.toggle("dark", value === "dark");
        }, theme);
        await page.screenshot({
          path: path.join(output!, `web-photos-${width}-${theme}-loaded.png`),
          animations: "disabled",
          timeout: 15_000,
        });
      }
    }
    const fresh = new URL(await run("web", "--no-browser"));
    fresh.pathname = "/photos";
    await page.setViewportSize({ width: 1440, height: 960 });
    await page.goto("about:blank");
    await page.goto(fresh.href);
    await expect(page.getByRole("combobox", { name: /^Grid density/ })).toContainText("Compact");
    await expect(scroll.locator("img").first()).toBeVisible();
    await expect(
      page.getByRole("navigation", { name: "Timeline" }).locator(".rail-year"),
    ).toHaveCount(9);
    for (const width of [1440, 400]) {
      await page.setViewportSize({ width, height: 960 });
      await waitForPhotoRequests(page);
      for (const theme of ["light", "dark"]) {
        await page.evaluate((value) => {
          localStorage.setItem("docbank-theme", value);
          document.documentElement.classList.toggle("dark", value === "dark");
        }, theme);
        await page.screenshot({
          path: path.join(output!, `web-photos-${width}-${theme}.png`),
          animations: "disabled",
        });
      }
    }
  } finally {
    if (process.env.DOCBANK_KEEP_PHOTO_PREVIEW) {
      const previewURL = new URL(await run("web", "--no-browser"));
      previewURL.pathname = "/photos";
      await writeFile(
        path.join(output!, "photos-preview.json"),
        JSON.stringify({ url: previewURL.href, workspace }, null, 2),
      );
    } else if (!process.env.DOCBANK_PHOTO_PROOF_WORKSPACE) {
      await dispose();
    }
  }
});

test("photo loupe keeps painted geometry and crop through delayed resolution upgrades", async ({
  page,
}) => {
  test.setTimeout(300_000);
  const workspace = await mkdtemp(path.join(repository, ".superpowers", "loupe-geometry-"));
  const env = {
    ...process.env,
    DOCBANK_HOME: path.join(workspace, "vault"),
    DOCBANK_LOCK_DIR: path.join(workspace, "locks"),
    DOCBANK_TELEMETRY_ENABLED: "0",
  };
  const run = async (...args: string[]) =>
    (await exec(binary, args, { cwd: repository, env, timeout: 60_000 })).stdout.trim();
  const evidence = [];
  let previewURL = "";
  try {
    await mkdir(output!, { recursive: true });
    await exec(
      "go",
      ["run", "-tags", "fts5", "./frontend/screenshots/photos-fixture.go", env.DOCBANK_HOME, "12"],
      { cwd: repository, env, timeout: 240_000 },
    );
    await page.addInitScript(() => Object.defineProperty(window, "caches", { value: undefined }));
    for (const width of [1440, 400]) {
      await page.setViewportSize({ width, height: 960 });
      const url = new URL(await run("web", "--no-browser"));
      url.pathname = "/photos";
      await page.goto("about:blank");
      const listing = page.waitForResponse(
        (response) => response.url().endsWith("/photos/assets/query") && response.ok(),
      );
      await page.goto(url.href);
      const rows = (await (await listing).json()).items;
      const row = rows.find(
        (item: { name: string }) =>
          item.name === `Synthetic-photo-${width === 1440 ? "00002" : "00008"}.jpg`,
      );
      let releaseFit!: () => void, releaseLarge!: () => void, releaseOriginal!: () => void;
      const fitHold = new Promise<void>((resolve) => (releaseFit = resolve)),
        largeHold = new Promise<void>((resolve) => (releaseLarge = resolve)),
        originalHold = new Promise<void>((resolve) => (releaseOriginal = resolve));
      const preparePattern = `**/api/v1/photos/assets/${row.asset_id}/preview`;
      await page.route(preparePattern, async (route) => {
        await (route.request().postDataJSON().size === "fit" ? fitHold : largeHold);
        await route.continue();
      });
      await page.route("**/api/daemon/web-download**", async (route) => {
        await originalHold;
        await route.continue();
      });
      await page.locator(`[data-asset="${row.asset_id}"] .photo-image`).press("Enter");
      const viewport = page.locator(".photo-viewport"),
        image = viewport.locator("img");
      await expect(page.getByText("Grid preview", { exact: true })).toBeVisible();
      const measure = async (tier: string) => {
        await image.evaluate(async (element) => {
          await (element as HTMLImageElement).decode();
        });
        const geometry = await image.evaluate((element) => {
          const image = element as HTMLImageElement,
            box = image.getBoundingClientRect(),
            viewport = image.closest(".photo-viewport")!.getBoundingClientRect();
          const scale = Math.min(box.width / image.naturalWidth, box.height / image.naturalHeight);
          const paint = {
            x: box.x + (box.width - image.naturalWidth * scale) / 2,
            y: box.y + (box.height - image.naturalHeight * scale) / 2,
            width: image.naturalWidth * scale,
            height: image.naturalHeight * scale,
          };
          return {
            natural: { width: image.naturalWidth, height: image.naturalHeight },
            element: { x: box.x, y: box.y, width: box.width, height: box.height },
            paint,
            aspect: paint.width / paint.height,
            crop: [
              Math.max(0, (viewport.left - paint.x) / paint.width),
              Math.max(0, (viewport.top - paint.y) / paint.height),
              Math.min(1, (viewport.right - paint.x) / paint.width),
              Math.min(1, (viewport.bottom - paint.y) / paint.height),
            ],
            transform: (image.parentElement as HTMLElement).style.transform,
          };
        });
        const screenshot = await viewport.screenshot({
          path: path.join(output!, `web-photo-geometry-${width}-${tier}.png`),
          animations: "disabled",
        });
        const pixels = await page.evaluate(async (base64) => {
          const bitmap = await createImageBitmap(
            new Blob([Uint8Array.from(atob(base64), (character) => character.charCodeAt(0))], {
              type: "image/png",
            }),
          );
          const canvas = document.createElement("canvas");
          canvas.width = bitmap.width;
          canvas.height = bitmap.height;
          const context = canvas.getContext("2d")!;
          context.drawImage(bitmap, 0, 0);
          bitmap.close();
          const { data } = context.getImageData(0, 0, canvas.width, canvas.height);
          let left = canvas.width,
            top = canvas.height,
            right = -1,
            bottom = -1;
          const columns = new Array<number>(canvas.width).fill(0),
            rows = new Array<number>(canvas.height).fill(0);
          const samples = [];
          for (let y = 0; y < canvas.height; y++)
            for (let x = 0; x < canvas.width; x++) {
              const i = (y * canvas.width + x) * 4,
                r = data[i],
                g = data[i + 1],
                b = data[i + 2];
              if (b > r + 45 && g > r + 35) {
                columns[x]++;
                rows[y]++;
              }
              if (x % 8 === 4 && y % 8 === 4) samples.push(r, g, b);
            }
          for (let x = 0; x < columns.length; x++)
            if (columns[x] > 100) {
              left = Math.min(left, x);
              right = Math.max(right, x);
            }
          for (let y = 0; y < rows.length; y++)
            if (rows[y] > 100) {
              top = Math.min(top, y);
              bottom = Math.max(bottom, y);
            }
          return {
            bounds: { x: left, y: top, width: right - left + 1, height: bottom - top + 1 },
            samples,
          };
        }, screenshot.toString("base64"));
        return { tier, ...geometry, ...pixels };
      };
      const resting = await measure("grid-rest");
      expect(resting.bounds.width / resting.bounds.height).toBeCloseTo(resting.aspect, 2);
      await viewport.dblclick();
      const box = (await viewport.boundingBox())!;
      await page.mouse.move(box.x + box.width / 2, box.y + box.height / 2);
      await page.mouse.down();
      await page.mouse.move(box.x + box.width / 2 + 32, box.y + box.height / 2 + 19);
      await page.mouse.up();
      const grid = await measure("grid");
      const stages = [resting, grid];
      for (const tier of ["fit", "large", "original-pending", "original"]) {
        if (tier === "fit") releaseFit();
        else if (tier === "large") releaseLarge();
        else if (tier === "original-pending") {
          const requested = page.waitForRequest((request) =>
            request.url().includes("/api/daemon/web-download"),
          );
          await page.getByRole("button", { name: "View original", exact: true }).click();
          await requested;
        } else releaseOriginal();
        await expect(
          page.getByText(
            tier === "original" ? "Original" : `${tier === "fit" ? "Fit" : "Large"} preview`,
            { exact: true },
          ),
        ).toBeVisible({ timeout: 60_000 });
        const current = await measure(tier);
        stages.push(current);
        await writeFile(
          path.join(output!, "geometryproof.json"),
          JSON.stringify(
            [...evidence, { width, stages: stages.map(({ samples, ...stage }) => stage) }],
            null,
            2,
          ),
        );
        // Each preview size rounds its height to whole pixels, so the pan can shift by a fraction.
        const pan = (transform: string) => transform.match(/-?[\d.]+/g)!.map(Number);
        for (const [i, value] of pan(grid.transform).entries())
          expect(Math.abs(pan(current.transform)[i]! - value)).toBeLessThan(0.1);
        expect(current.aspect).toBeCloseTo(grid.aspect, 2);
        for (let i = 0; i < grid.crop.length; i++)
          expect(Math.abs(current.crop[i] - grid.crop[i])).toBeLessThan(0.002);
        // The original-loading spinner can wrap the existing mobile toolbar.
        if (tier === "original-pending") continue;
        for (const key of ["x", "y", "width", "height"] as const)
          expect(Math.abs(current.element[key] - grid.element[key])).toBeLessThan(1);
        for (const key of ["x", "y", "width", "height"] as const)
          expect(Math.abs(current.bounds[key] - grid.bounds[key])).toBeLessThanOrEqual(2);
        const changed =
          current.samples.filter((value, i) => Math.abs(value - grid.samples[i]) > 20).length /
          grid.samples.length;
        expect(changed).toBeLessThan(0.04);
        Object.assign(current, { changedPixelFraction: changed });
      }
      evidence.push({ width, stages: stages.map(({ samples, ...stage }) => stage) });
      previewURL = page.url();
      await page.screenshot({
        path: path.join(output!, `web-photo-geometry-${width}-viewer.png`),
        animations: "disabled",
      });
      await page.keyboard.press("Escape");
      await page.unroute(preparePattern);
      await page.unroute("**/api/daemon/web-download**");
    }
    await writeFile(path.join(output!, "geometryproof.json"), JSON.stringify(evidence, null, 2));
  } finally {
    if (process.env.DOCBANK_KEEP_PHOTO_PREVIEW) {
      const url = new URL(await run("web", "--no-browser"));
      url.pathname = "/photos";
      if (previewURL)
        url.hash += `&photo=${new URLSearchParams(new URL(previewURL).hash.slice(1)).get("photo")}`;
      await writeFile(
        path.join(output!, "geometry-preview.json"),
        JSON.stringify({ url: url.href, workspace, binary }, null, 2),
      );
    } else {
      await run("daemon", "stop");
      await rm(workspace, { recursive: true, force: true, maxRetries: 10, retryDelay: 500 });
    }
  }
});

test("photo loupe opens, upgrades, navigates, restores focus and reloads a direct URL", async ({
  page,
  browser,
}) => {
  test.setTimeout(480_000);
  const workspace = await mkdtemp(path.join(repository, ".superpowers", "loupe-proof-"));
  const vault = path.join(workspace, "vault");
  const env = {
    ...process.env,
    DOCBANK_HOME: vault,
    DOCBANK_LOCK_DIR: path.join(workspace, "locks"),
    DOCBANK_TELEMETRY_ENABLED: "0",
  };
  const run = async (...args: string[]) =>
    (await exec(binary, args, { cwd: repository, env, timeout: 60_000 })).stdout.trim();
  let assetID = "";
  const errors: string[] = [];
  page.on("pageerror", (error) => errors.push(error.message));
  try {
    await mkdir(output!, { recursive: true });
    await exec(
      "go",
      [
        "run",
        "-tags",
        "fts5",
        "./frontend/screenshots/photos-fixture.go",
        "-unavailable",
        vault,
        "300",
      ],
      { cwd: repository, env, timeout: 240_000 },
    );
    const webURL = new URL(await run("web", "--no-browser"));
    webURL.pathname = "/photos";
    await silencePhotoEvents(page);
    await page.goto(webURL.href);
    const scroll = page.getByTestId("photo-scroll");
    await expect(scroll.locator("img").first()).toBeVisible();
    await expect(page.getByText("300 photos", { exact: true })).toBeVisible();
    await expect(page.locator(".photo-pill")).toHaveCount(0);
    await scroll.evaluate((element) => (element.scrollTop = 400));
    const opening = scroll
      .locator("[data-asset]")
      .filter({ has: page.locator("img") })
      .first();
    assetID = (await opening.getAttribute("data-asset"))!;
    const firstLoadedID = assetID;
    const button = scroll.locator(`[data-asset="${assetID}"] .photo-image`);
    const separate = scroll.locator(`[data-asset]:not([data-asset="${assetID}"])`).first();
    const separateID = (await separate.getAttribute("data-asset"))!;
    await separate.getByRole("checkbox").click();
    await button.dblclick();
    const position = await scroll.evaluate((element) => element.scrollTop);
    await expect(scroll.locator(`[data-asset="${assetID}"]`).getByRole("checkbox")).toBeChecked();
    await expect(
      scroll.locator(`[data-asset="${separateID}"]`).getByRole("checkbox"),
    ).not.toBeChecked();
    await expect(page.getByRole("dialog", { name: /^Photo viewer/ })).toBeVisible();
    await expect(page.getByText("Fit preview", { exact: true })).toBeVisible({ timeout: 60_000 });
    const viewport = page.locator(".photo-viewport");
    await viewport.dblclick();
    const transform = await page
      .locator(".pan")
      .evaluate((element) => (element as HTMLElement).style.transform);
    await expect(page.getByText("Large preview", { exact: true })).toBeVisible({ timeout: 60_000 });
    expect(
      await page.locator(".pan").evaluate((element) => (element as HTMLElement).style.transform),
    ).toBe(transform);
    await page.getByRole("button", { name: "Reset zoom", exact: true }).click();
    await expect(viewport).not.toHaveAttribute("data-zoomed");
    await page.keyboard.press("ArrowRight");
    await expect(page).not.toHaveURL(new RegExp(`photo=${assetID}`));
    await page
      .getByRole("navigation", { name: "Photos in current result" })
      .getByRole("button")
      .first()
      .click();
    await page.keyboard.press("Escape");
    await expect(page.getByRole("dialog", { name: /^Photo viewer/ })).toHaveCount(0);
    await expect
      .poll(() => scroll.evaluate((element) => element.scrollTop))
      .toBeCloseTo(position, 0);
    await expect(button).toBeFocused();
    await expect(page.getByText("1 selected photo", { exact: true })).toBeVisible();
    await scroll.evaluate((element) => (element.scrollTop = 1200));
    await page.evaluate(
      () => new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve))),
    );
    const forwardID = await scroll.evaluate(
      (element) =>
        [...element.querySelectorAll<HTMLElement>("[data-asset]")].find(
          (cell) => cell.getBoundingClientRect().top >= element.getBoundingClientRect().top,
        )!.dataset.asset!,
    );
    const forwardFocus = scroll.locator(`[data-asset="${forwardID}"] .photo-image`);
    await forwardFocus.evaluate((element) =>
      (element as HTMLElement).focus({ preventScroll: true }),
    );
    const forwardPosition = await scroll.evaluate((element) => element.scrollTop);
    await page.goForward();
    await expect(page.getByRole("dialog", { name: /^Photo viewer/ })).toBeVisible();
    await page.keyboard.press("Escape");
    await expect(page.getByRole("dialog", { name: /^Photo viewer/ })).toHaveCount(0);
    await expect
      .poll(() => scroll.evaluate((element) => element.scrollTop))
      .toBeCloseTo(forwardPosition, 0);
    await expect(forwardFocus).toBeFocused();
    await scroll.locator(`[data-asset="${forwardID}"] .open-photo`).focus();
    await scroll.locator(`[data-asset="${forwardID}"] .open-photo`).press("Enter");
    await expect(page.getByRole("dialog", { name: /^Photo viewer/ })).toBeVisible();
    await page.keyboard.press("Escape");
    await expect(page.getByText("1 selected photo", { exact: true })).toBeVisible();
    await forwardFocus.press("Enter");
    await expect(page.getByRole("dialog", { name: /^Photo viewer/ })).toBeVisible();
    await page.keyboard.press("Escape");
    await expect(page.getByText("1 selected photo", { exact: true })).toBeVisible();
    await scroll.evaluate((element) => (element.scrollTop = 400));
    await page.evaluate(
      () => new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve))),
    );
    const aID = await scroll.evaluate(
      (element) =>
        [...element.querySelectorAll<HTMLElement>("[data-asset]")].find(
          (cell) => cell.getBoundingClientRect().top >= element.getBoundingClientRect().top,
        )!.dataset.asset!,
    );
    const aOpen = scroll.locator(`[data-asset="${aID}"] .open-photo`);
    await aOpen.focus();
    const aPosition = await scroll.evaluate((element) => element.scrollTop);
    await aOpen.press("Enter");
    await page.getByRole("button", { name: "System", exact: true }).click();
    await expect(page.getByRole("dialog", { name: "System" })).toBeVisible();
    const systemURL = page.url();
    await page.keyboard.press("Escape");
    await expect(page.getByRole("dialog", { name: "System" })).toHaveCount(0);
    await expect(page.getByRole("dialog", { name: /^Photo viewer/ })).toBeFocused();
    await expect(page).toHaveURL(systemURL);
    await page.getByRole("button", { name: "Documents", exact: true }).click();
    await page.goBack();
    await expect(page.getByRole("navigation", { name: "Photos in current result" })).toBeVisible();
    const returnedA = page.url();
    await page.keyboard.press("ArrowRight");
    await expect(page).not.toHaveURL(returnedA);
    await page.keyboard.press("ArrowLeft");
    await expect(page).toHaveURL(returnedA);
    await page.getByRole("button", { name: "Documents", exact: true }).click();
    await page.getByRole("button", { name: "Photos", exact: true }).click();
    await expect(page.getByRole("dialog", { name: /^Photo viewer/ })).toHaveCount(0);
    await expect(page.getByRole("button", { name: "Photos", exact: true })).toBeFocused();
    await expect
      .poll(() => scroll.evaluate((element) => element.scrollTop))
      .toBeCloseTo(aPosition, 0);
    await scroll.evaluate((element) => (element.scrollTop = 1200));
    await page.evaluate(
      () => new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve))),
    );
    const cID = await scroll.evaluate(
      (element) =>
        [...element.querySelectorAll<HTMLElement>("[data-asset]")].find(
          (cell) => cell.getBoundingClientRect().top >= element.getBoundingClientRect().top,
        )!.dataset.asset!,
    );
    const cOpen = scroll.locator(`[data-asset="${cID}"] .open-photo`);
    await cOpen.focus();
    const cPosition = await scroll.evaluate((element) => element.scrollTop);
    await cOpen.press("Enter");
    await page.keyboard.press("Escape");
    await expect
      .poll(() => scroll.evaluate((element) => element.scrollTop))
      .toBeCloseTo(cPosition, 0);
    await expect(cOpen).toBeFocused();
    await page.goBack();
    await expect(page).not.toHaveURL(/\/photos/);
    await page.goBack();
    await expect(page).toHaveURL(returnedA);
    await expect(page.getByRole("navigation", { name: "Photos in current result" })).toBeVisible();
    await page.keyboard.press("Escape");
    await expect
      .poll(() => scroll.evaluate((element) => element.scrollTop))
      .toBeCloseTo(aPosition, 0);
    await expect(aOpen).toBeFocused();
    // A late refresh would clear the failed page below before the test can retry it.
    const pagingURL = new URL(await run("web", "--no-browser"));
    pagingURL.pathname = "/photos";
    await page.goto("about:blank");
    await openAndRefresh(page, pagingURL.href);
    await expect(scroll.locator("img").first()).toBeVisible();
    let releaseContinuation!: () => void;
    let continuationRequested!: () => void;
    const continuationHold = new Promise<void>((resolve) => (releaseContinuation = resolve));
    const continuationPending = new Promise<void>((resolve) => (continuationRequested = resolve));
    await page.route(
      "**/api/v1/photos/assets/query",
      async (route) => {
        continuationRequested();
        await continuationHold;
        await route.abort("failed");
      },
      { times: 1 },
    );
    await scroll.evaluate(
      (element) => (element.scrollTop = element.scrollHeight - element.clientHeight - 400),
    );
    await continuationPending;
    await expect(page.getByText("300 photos", { exact: true })).toBeVisible();
    await expect(page.locator(".photo-pill")).toBeVisible();
    const last = scroll.locator("[data-asset]").last();
    await last.locator(".photo-image").dblclick();
    const before = await page.locator(".caption strong").innerText();
    await page.keyboard.press("ArrowRight");
    releaseContinuation();
    await expect(page.locator(".photo-pill")).toHaveCount(0);
    const viewer = page.getByRole("dialog", { name: /^Photo viewer/ });
    await expect(viewer.getByRole("button", { name: "Retry navigation" })).toBeVisible();
    await expect(page.locator(".caption strong")).toHaveText(before);
    const failedURL = page.url(),
      gesture = await page.context().newCDPSession(page);
    const bounds = (await page.locator(".photo-viewport").boundingBox())!,
      x = bounds.x + bounds.width / 2,
      y = bounds.y + bounds.height / 2;
    await gesture.send("Input.dispatchTouchEvent", { type: "touchStart", touchPoints: [{ x, y }] });
    await gesture.send("Input.dispatchTouchEvent", {
      type: "touchMove",
      touchPoints: [{ x: x - 150, y }],
    });
    await gesture.send("Input.dispatchTouchEvent", { type: "touchEnd", touchPoints: [] });
    await gesture.detach();
    await expect(page).toHaveURL(failedURL);
    await expect(page.locator(".pan")).toHaveCSS("transform", "matrix(1, 0, 0, 1, 0, 0)");
    await expect(page.getByText("Fit preview", { exact: true })).toBeVisible({ timeout: 60_000 });
    await expect
      .poll(() =>
        viewer
          .locator(".filmstrip img")
          .evaluateAll((images) =>
            images.every((image) => (image as HTMLImageElement).naturalWidth > 0),
          ),
      )
      .toBe(true);
    for (const theme of ["light", "dark"]) {
      await page.evaluate((value) => {
        localStorage.setItem("docbank-theme", value);
        document.documentElement.classList.toggle("dark", value === "dark");
      }, theme);
      await page.screenshot({
        path: path.join(output!, `web-photo-loupe-retry-1440-${theme}.png`),
        animations: "disabled",
      });
    }
    const continued = page.waitForResponse(
      (response) => response.url().endsWith("/photos/assets/query") && response.ok(),
    );
    await viewer.getByRole("button", { name: "Retry navigation" }).click();
    const continuation = await (await continued).json();
    const terminalID = continuation.items.find(
      (item: { name: string }) => item.name === "Synthetic-unavailable.jpg",
    ).asset_id;
    await expect(page.locator(".caption strong")).toHaveText(before);
    await page.keyboard.press("ArrowRight");
    await expect(page.locator(".caption strong")).not.toHaveText(before);
    await expect(page.locator(".photo-bar .toolbar-actions > span[title]")).toHaveText(
      "300 photos",
    );
    await expect(page.locator(".photo-pill")).toHaveCount(0);
    await page.getByRole("button", { name: "View original", exact: true }).click();
    await expect(page.getByText("Original", { exact: true })).toBeVisible({ timeout: 60_000 });
    const details = page.getByRole("complementary", { name: "Photo details" });
    await expect(details.getByText(/^(Canon Canon EOS R6|Nikon Nikon Z6)$/)).toBeVisible();
    for (const width of [1440, 400]) {
      await page.setViewportSize({ width, height: 960 });
      for (const theme of ["light", "dark"]) {
        await page.evaluate((value) => {
          localStorage.setItem("docbank-theme", value);
          document.documentElement.classList.toggle("dark", value === "dark");
        }, theme);
        await page.screenshot({
          path: path.join(output!, `web-photo-loupe-${width}-${theme}.png`),
          animations: "disabled",
        });
      }
    }
    assetID = new URL(page.url()).hash.slice("#photo=".length);
    await page.reload();
    await expect(page.getByText("Open your Docbank", { exact: true })).toBeVisible();
    const directURL = new URL(await run("web", "--no-browser"));
    directURL.pathname = "/photos";
    directURL.hash += `&photo=${assetID}`;
    await page.goto("about:blank");
    await page.goto(directURL.href);
    await expect(page.getByText("Fit preview", { exact: true })).toBeVisible({ timeout: 60_000 });
    await expect(page).toHaveURL(new RegExp(`#photo=${assetID}$`));
    await expect(page.getByRole("navigation", { name: "Photos in current result" })).toHaveCount(0);
    await page.keyboard.press("Escape");
    await expect(page).not.toHaveURL(/#photo=/);
    let releaseListing!: () => void;
    const listingHold = new Promise<void>((resolve) => (releaseListing = resolve));
    const listingRoute = async (route: import("@playwright/test").Route) => {
      if (route.request().postDataJSON().query.filters?.asset_ids) await route.abort("failed");
      else {
        await listingHold;
        await route.continue();
      }
    };
    await page.route("**/api/v1/photos/assets/query", listingRoute);
    const lookupURL = new URL(await run("web", "--no-browser"));
    lookupURL.pathname = "/photos";
    lookupURL.hash += `&photo=${firstLoadedID}`;
    await page.goto("about:blank");
    await page.goto(lookupURL.href);
    await expect(page.locator(".photo-loupe .loupe-error")).toContainText("Failed to fetch");
    releaseListing();
    await expect(page.getByText("300 photos", { exact: true })).toBeVisible();
    await expect(page.locator(".photo-pill")).toHaveCount(0);
    await expect(page.locator(".photo-loupe .loupe-error")).toContainText("Failed to fetch");
    await expect(page.getByText("Fit preview", { exact: true })).toHaveCount(0);
    await page.unroute("**/api/v1/photos/assets/query", listingRoute);
    await page.getByRole("button", { name: "Reload photo" }).click();
    await expect(page.getByText("Fit preview", { exact: true })).toBeVisible({ timeout: 60_000 });
    await expect(page.locator(".photo-loupe .loupe-error")).toHaveCount(0);
    const reloadURL = new URL(await run("web", "--no-browser"));
    reloadURL.pathname = "/photos";
    await page.goto("about:blank");
    await page.goto(reloadURL.href);
    await expect(page.getByText("300 photos", { exact: true })).toBeVisible();
    await expect(page.locator(".photo-pill")).toHaveCount(0);
    await scroll.locator("[data-asset]").first().getByRole("checkbox").click();
    await page.route("**/api/v1/photos/assets/query", async (route) => route.abort("failed"), {
      times: 1,
    });
    await page.evaluate((id) => {
      history.pushState(null, "", `/photos#photo=${id}`);
      window.dispatchEvent(new PopStateEvent("popstate"));
    }, assetID);
    await expect(page.locator(".photo-loupe .loupe-error")).toContainText("Failed to fetch");
    const failedDirectURL = page.url();
    await page.screenshot({
      path: path.join(output!, "web-photo-loupe-reload-400-dark.png"),
      animations: "disabled",
    });
    await page.getByRole("button", { name: "Reload photo" }).click();
    await expect(page.getByText("Fit preview", { exact: true })).toBeVisible({ timeout: 60_000 });
    await expect(page).toHaveURL(failedDirectURL);
    await page.keyboard.press("Escape");
    await expect(page.getByText("1 selected photo", { exact: true })).toBeVisible();
    for (const operation of ["preview", "original"]) {
      const freshURL = new URL(await run("web", "--no-browser"));
      freshURL.pathname = "/photos";
      let staleID = "";
      // Every listing stays stale until Reload, including the refresh that follows opening.
      const staleListing = async (route: Route) => {
        const url = new URL(route.request().url()),
          host = url.host;
        url.hostname = "127.0.0.1";
        const response = await route.fetch({
          url: url.href,
          headers: { ...(await route.request().allHeaders()), host },
        });
        const body = await response.json();
        staleID ||= body.items[0].asset_id;
        for (const item of body.items) {
          if (item.asset_id !== staleID) continue;
          item.content_version_id = "00000000-0000-4000-8000-000000000001";
          if (operation === "preview") item.previews.fit = { state: "missing" };
        }
        await route.fulfill({ response, json: body });
      };
      await page.route("**/api/v1/photos/assets/query", staleListing);
      await page.goto("about:blank");
      await page.goto(freshURL.href);
      await expect(scroll.locator("img").first()).toBeVisible();
      await scroll.locator("[data-asset]").nth(1).getByRole("checkbox").click();
      await scroll.locator(`[data-asset="${staleID}"] .photo-image`).press("Enter");
      if (operation === "original")
        await page.getByRole("button", { name: "View original", exact: true }).click();
      await expect(page.getByRole("button", { name: "Reload photo" })).toBeVisible();
      if (operation === "original")
        await expect(page.locator(".photo-loupe .loupe-error")).toContainText("Reload this photo");
      const staleURL = page.url();
      await page.unroute("**/api/v1/photos/assets/query", staleListing);
      await page.getByRole("button", { name: "Reload photo" }).click();
      await expect(page.getByText("Fit preview", { exact: true })).toBeVisible({ timeout: 60_000 });
      await expect(page).toHaveURL(staleURL);
      await page.keyboard.press("Escape");
      await expect(page.getByText("1 selected photo", { exact: true })).toBeVisible();
      await expect(scroll.locator(`[data-asset="${staleID}"] .photo-image`)).toBeFocused();
    }
    const replacementURL = new URL(await run("web", "--no-browser"));
    replacementURL.pathname = "/photos";
    // Leave first, so the wait cannot catch a response whose page is about to go.
    await page.goto("about:blank");
    const replacementListing = page.waitForResponse(
      (response) => response.url().endsWith("/photos/assets/query") && response.ok(),
    );
    // The refresh has to read the old version, before the replacement below.
    await openAndRefresh(page, replacementURL.href);
    const replacementRow = (await (await replacementListing).json()).items[0];
    const replacementCell = scroll.locator(
      `[data-asset="${replacementRow.asset_id}"] .photo-image`,
    );
    await expect(scroll.locator("img").first()).toBeVisible();
    await scroll.locator("[data-asset]").nth(1).getByRole("checkbox").click();
    await replacementCell.press("Enter");
    await expect(page.getByText("Fit preview", { exact: true })).toBeVisible({ timeout: 60_000 });
    const oldThumbnail = page.locator(`.filmstrip [data-asset="${replacementRow.asset_id}"] img`);
    await expect(oldThumbnail).toHaveAttribute("src", /^blob:/);
    const oldThumbnailURL = await oldThumbnail.getAttribute("src");
    const replacementFile = path.join(workspace, "replacement.jpg");
    await run("get", "/Synthetic-photo-00001.jpg", replacementFile);
    await page.keyboard.press("Escape");
    await expect(replacementCell).toBeFocused();
    await run("put", replacementFile, `/${replacementRow.name}`, "--mime-type", "image/jpeg");
    await withPhotoAPI(replacementURL, async () => {
      await expect
        .poll(
          async () =>
            (
              await listPhotoAssets(
                {
                  query: {
                    v: 1,
                    syntax: "advanced",
                    mode: "lexical",
                    text: "",
                    filters: { asset_ids: [replacementRow.asset_id] },
                    sort: { field: "capture_time", direction: "desc" },
                  },
                  page_size: 1,
                },
                { session: new URLSearchParams(replacementURL.hash.slice(1)).get("web_session")! },
              )
            ).items[0]?.previews.grid.state,
          { timeout: 60_000 },
        )
        .toBe("ready");
    });
    await page.evaluate(async () => {
      for (const name of await caches.keys()) {
        const cache = await caches.open(name);
        for (const key of await cache.keys()) await cache.delete(key);
      }
    });
    const obsoleteBytes = page.waitForResponse(
      (response) => response.url().includes("/previews/") && response.status() === 404,
    );
    await replacementCell.press("Enter");
    await obsoleteBytes;
    await expect(page.getByRole("button", { name: "Reload photo" })).toBeVisible();
    await page.screenshot({
      path: path.join(output!, "web-photo-loupe-replaced-400-dark.png"),
      animations: "disabled",
    });
    const replacedURL = page.url();
    await page.getByRole("button", { name: "Reload photo" }).click();
    await expect(page.getByText("Fit preview", { exact: true })).toBeVisible({ timeout: 60_000 });
    await expect(page).toHaveURL(replacedURL);
    await expect(oldThumbnail).toHaveAttribute("src", /^blob:/);
    await expect(oldThumbnail).not.toHaveAttribute("src", oldThumbnailURL!);
    await expect(page.locator(".photo-loupe .loupe-error")).toHaveCount(0);
    await page.keyboard.press("Escape");
    await expect(replacementCell).toBeFocused();
    await expect(page.getByText("1 selected photo", { exact: true })).toBeVisible();
    for (const delayed of [false, true]) {
      const progressive = await page.context().newPage();
      await progressive.addInitScript(() =>
        Object.defineProperty(window, "caches", { value: undefined }),
      );
      let selectedID = "",
        gridGeneration = "",
        releaseGrid!: () => void,
        releaseFit!: () => void;
      const gridHold = new Promise<void>((resolve) => (releaseGrid = resolve)),
        fitHold = new Promise<void>((resolve) => (releaseFit = resolve));
      await progressive.route(
        "**/api/v1/photos/assets/query",
        async (route) => {
          const url = new URL(route.request().url()),
            host = url.host;
          url.hostname = "127.0.0.1";
          const response = await route.fetch({
            url: url.href,
            headers: { ...(await route.request().allHeaders()), host },
          });
          const body = await response.json();
          selectedID = body.items[0].asset_id;
          gridGeneration = body.items[0].previews.grid.generation_id;
          await route.fulfill({ response });
        },
        { times: 1 },
      );
      await progressive.route("**/api/v1/photos/assets/*/previews/*", async (route) => {
        if (!route.request().url().includes(`/assets/${selectedID}/`)) {
          await route.continue();
          return;
        }
        if (route.request().url().endsWith(`/${gridGeneration}`)) {
          await gridHold;
          await route.abort("failed");
        } else {
          await fitHold;
          await route.continue();
        }
      });
      const progressiveURL = new URL(await run("web", "--no-browser"));
      progressiveURL.pathname = "/photos";
      await progressive.goto(progressiveURL.href, { waitUntil: "domcontentloaded" });
      await expect(progressive.getByText("300 photos", { exact: true })).toBeVisible();
      await expect(progressive.locator(".photo-pill")).toHaveCount(0);
      await progressive.locator(`[data-asset="${selectedID}"] .photo-image`).press("Enter");
      if (!delayed) {
        releaseGrid();
        await expect(progressive.locator(".photo-loupe .loupe-error")).toContainText(
          "Failed to fetch",
        );
      }
      releaseFit();
      await expect(progressive.getByText("Fit preview", { exact: true })).toBeVisible({
        timeout: 60_000,
      });
      if (delayed) {
        const failed = progressive.waitForEvent("requestfailed", {
          predicate: (request) =>
            request.url().includes(`/assets/${selectedID}/previews/${gridGeneration}`),
        });
        releaseGrid();
        await failed;
      }
      await expect(progressive.locator(".photo-loupe .loupe-error")).toHaveCount(0);
      await progressive.close();
    }
    const recovery = await page.context().newPage();
    await recovery.addInitScript(() =>
      Object.defineProperty(window, "caches", { value: undefined }),
    );
    const recoveryURL = new URL(await run("web", "--no-browser"));
    recoveryURL.pathname = "/photos";
    const recoveryListing = recovery.waitForResponse(
      (response) => response.url().endsWith("/photos/assets/query") && response.ok(),
    );
    await silencePhotoEvents(recovery);
    await openAndRefresh(recovery, recoveryURL.href);
    const recoveryRows = (await (await recoveryListing).json()).items;
    const retained = recoveryRows[0],
      neighbor = recoveryRows[1];
    await expect(recovery.locator(`[data-asset="${retained.asset_id}"] img`)).toBeVisible();
    await recovery.route(
      `**/api/v1/photos/assets/${neighbor.asset_id}/previews/${neighbor.previews.grid.generation_id}`,
      (route) => route.abort("failed"),
      { times: 1 },
    );
    await recovery.locator(`[data-asset="${retained.asset_id}"] .photo-image`).press("Enter");
    const railRetry = recovery.getByRole("button", { name: `Retry preview for ${neighbor.name}` });
    await expect(railRetry).toBeVisible();
    await expect(
      recovery.locator(`.filmstrip [data-asset="${neighbor.asset_id}"] .placeholder`),
    ).toContainText("Preview failed");
    for (const width of [1440, 400]) {
      await recovery.setViewportSize({ width, height: 960 });
      if (width === 400) await expect(recovery.locator(".filmstrip")).toBeHidden();
      await recovery.screenshot({
        path: path.join(output!, `web-photo-loupe-rail-retry-${width}-dark.png`),
        animations: "disabled",
      });
    }
    await recovery.setViewportSize({ width: 1440, height: 960 });
    const railLocation = recovery.url();
    await railRetry.click();
    await expect
      .poll(() =>
        recovery
          .locator(`.filmstrip [data-asset="${neighbor.asset_id}"] img`)
          .evaluate((image) => (image as HTMLImageElement).naturalWidth),
      )
      .toBeGreaterThan(0);
    await expect(recovery).toHaveURL(railLocation);
    await recovery.keyboard.press("Escape");
    await expect(recovery.getByRole("dialog", { name: /^Photo viewer/ })).toHaveCount(0);
    let releaseRefresh!: () => void, enteredRefresh!: () => void;
    const refreshHold = new Promise<void>((resolve) => (releaseRefresh = resolve)),
      refreshPending = new Promise<void>((resolve) => (enteredRefresh = resolve));
    await recovery.route(
      "**/api/v1/photos/assets/query",
      async (route) => {
        const body = route.request().postDataJSON();
        body.query.filters = { asset_ids: [neighbor.asset_id] };
        delete body.cursor;
        const url = new URL(route.request().url()),
          host = url.host;
        url.hostname = "127.0.0.1";
        const response = await route.fetch({
          url: url.href,
          headers: { ...(await route.request().allHeaders()), host },
          postData: JSON.stringify(body),
        });
        enteredRefresh();
        await refreshHold;
        await route.fulfill({ response });
      },
      { times: 1 },
    );
    await recovery.getByRole("button", { name: "More photo actions" }).click();
    await recovery.getByRole("menuitem", { name: "Refresh previews" }).click();
    await refreshPending;
    let failRetainedFit = true;
    await recovery.route(`**/api/v1/photos/assets/${retained.asset_id}/previews/*`, (route) =>
      failRetainedFit && !route.request().url().endsWith(`/${retained.previews.grid.generation_id}`)
        ? route.abort("failed")
        : route.continue(),
    );
    await recovery.locator(`[data-asset="${retained.asset_id}"] .photo-image`).press("Enter");
    releaseRefresh();
    const recoveryAlert = recovery.locator(".photo-loupe .loupe-error");
    await expect(recoveryAlert).toContainText("This photo is no longer in the refreshed result.");
    await expect(recoveryAlert).toContainText("Failed to fetch");
    await expect(recovery.getByRole("button", { name: "Reload photo" })).toBeVisible();
    await expect(
      recovery.getByRole("button", { name: "Retry preview", exact: true }),
    ).toBeVisible();
    for (const width of [1440, 400]) {
      await recovery.setViewportSize({ width, height: 960 });
      await recovery.screenshot({
        path: path.join(output!, `web-photo-loupe-membership-failure-${width}-dark.png`),
        animations: "disabled",
      });
    }
    await expect(recovery.getByRole("button", { name: "Reload photo" })).toBeEnabled();
    await recovery.route("**/api/v1/photos/assets/query", (route) => route.abort("failed"), {
      times: 1,
    });
    await recovery.getByRole("button", { name: "Reload photo" }).click();
    await expect(recoveryAlert.locator(":scope > span")).toHaveCount(3);
    failRetainedFit = false;
    await recovery.getByRole("button", { name: "Retry preview", exact: true }).click();
    await expect(recovery.getByText("Fit preview", { exact: true })).toBeVisible({
      timeout: 60_000,
    });
    await expect(recoveryAlert).toContainText("This photo is no longer in the refreshed result.");
    await expect(recoveryAlert).toContainText("Failed to fetch");
    await recovery.getByRole("button", { name: "Reload photo" }).click();
    await expect(recoveryAlert.locator(":scope > span")).toHaveCount(1);
    await writeFile(
      path.join(output!, "browserproof.json"),
      JSON.stringify(
        {
          railRetry: true,
          cacheDisabled: true,
          retainedMembershipWithPreviewFailure: true,
          retainedMembershipWithLookupFailure: true,
          previewRetry: true,
          reloadRecovery: true,
          widths: [1440, 400],
          binary,
        },
        null,
        2,
      ),
    );
    await recovery.close();
    const stalePaging = await page.context().newPage(),
      staleScroll = stalePaging.getByTestId("photo-scroll");
    const stalePagingURL = new URL(await run("web", "--no-browser"));
    stalePagingURL.pathname = "/photos";
    await silencePhotoEvents(stalePaging);
    await openAndRefresh(stalePaging, stalePagingURL.href);
    await expect(stalePaging.getByText("300 photos", { exact: true })).toBeVisible();
    await expect(stalePaging.locator(".photo-pill")).toHaveCount(0);
    await stalePaging.route("**/api/v1/photos/assets/query", (route) => route.abort("failed"), {
      times: 1,
    });
    await staleScroll.evaluate(
      (element) => (element.scrollTop = element.scrollHeight - element.clientHeight - 400),
    );
    await expect(stalePaging.locator(".photo-error")).toContainText("Failed to fetch");
    await staleScroll.locator("[data-asset]").last().locator(".photo-image").press("Enter");
    const stalePageURL = stalePaging.url(),
      staleName = await stalePaging.locator(".caption strong").innerText();
    await stalePaging.getByRole("button", { name: "Retry navigation" }).click();
    await expect(stalePaging.locator(".photo-bar .toolbar-actions > span[title]")).toHaveText(
      "300 photos",
    );
    await expect(stalePaging.locator(".photo-pill")).toHaveCount(0);
    await expect(stalePaging).toHaveURL(stalePageURL);
    await expect(stalePaging.locator(".caption strong")).toHaveText(staleName);
    await stalePaging.keyboard.press("ArrowRight");
    await expect(stalePaging).not.toHaveURL(stalePageURL);
    await stalePaging.close();
    const touchContext = await browser.newContext({
      hasTouch: true,
      viewport: { width: 400, height: 960 },
      deviceScaleFactor: Number(process.env.DOCBANK_SCREENSHOT_SCALE ?? 1),
      colorScheme: "dark",
    });
    let touch = await touchContext.newPage();
    touch.setDefaultTimeout(15_000);
    await silencePhotoEvents(touch);
    const touchURL = new URL(await run("web", "--no-browser"));
    touchURL.pathname = "/photos";
    await touch.goto(touchURL.href);
    const cells = touch.locator("[data-asset]");
    await expect(cells.first().locator("img")).toBeVisible();
    const firstID = (await cells.first().getAttribute("data-asset"))!;
    const secondID = (await cells.nth(1).getAttribute("data-asset"))!;
    const a = touch.locator(`[data-asset="${firstID}"]`),
      b = touch.locator(`[data-asset="${secondID}"]`);
    await a.locator(".photo-image").click();
    await expect(touch.getByRole("dialog", { name: /^Photo viewer/ })).toHaveCount(0);
    await expect(touch.getByText("1 selected photo", { exact: true })).toBeVisible();
    await touch.getByRole("button", { name: "Clear selection" }).tap();
    await a.getByRole("checkbox").tap();
    const selectedTapBox = (await b.locator(".photo-image").boundingBox())!;
    const selectedTapX = selectedTapBox.x + selectedTapBox.width / 2,
      selectedTapY = selectedTapBox.y + selectedTapBox.height / 2;
    await touch.touchscreen.tap(selectedTapX, selectedTapY);
    await touch.touchscreen.tap(selectedTapX, selectedTapY);
    await expect(touch.getByRole("dialog", { name: /^Photo viewer/ })).toHaveCount(1);
    await touch.keyboard.press("Escape");
    await expect(b.locator(".photo-image")).toBeFocused();
    await expect(a.getByRole("checkbox")).toBeChecked();
    await expect(b.getByRole("checkbox")).toBeChecked();
    await a.locator(".photo-image").tap();
    await a.getByRole("checkbox").tap();
    await a.locator(".photo-image").tap();
    await expect(touch.getByRole("dialog", { name: /^Photo viewer/ })).toHaveCount(0);
    await expect(b.getByRole("checkbox")).toBeChecked();
    await expect(a.getByRole("checkbox")).not.toBeChecked();
    await expect(touch.getByText("1 selected photo", { exact: true })).toBeVisible();
    await touch.getByRole("button", { name: "Clear selection" }).tap();
    const emptyTapBox = (await a.locator(".photo-image").boundingBox())!;
    const emptyTapX = emptyTapBox.x + emptyTapBox.width / 2,
      emptyTapY = emptyTapBox.y + emptyTapBox.height / 2;
    await touch.touchscreen.tap(emptyTapX, emptyTapY);
    await touch.touchscreen.tap(emptyTapX, emptyTapY);
    await expect(touch.getByRole("dialog", { name: /^Photo viewer/ })).toHaveCount(1);
    await expect(touch.getByText("Fit preview", { exact: true })).toBeVisible({ timeout: 60_000 });
    const swipe = async (direction: -1 | 1) => {
      const box = (await touch.locator(".photo-viewport").boundingBox())!;
      const session = await touchContext.newCDPSession(touch);
      const x = box.x + box.width / 2,
        y = box.y + box.height / 2;
      await session.send("Input.dispatchTouchEvent", {
        type: "touchStart",
        touchPoints: [{ x, y }],
      });
      await session.send("Input.dispatchTouchEvent", {
        type: "touchMove",
        touchPoints: [{ x: x - direction * 150, y }],
      });
      await session.send("Input.dispatchTouchEvent", { type: "touchEnd", touchPoints: [] });
      await session.detach();
      await expect(touch.locator(".pan")).toHaveCSS("transform", "matrix(1, 0, 0, 1, 0, 0)");
    };
    const boundaryURL = touch.url();
    await swipe(-1);
    await expect(touch).toHaveURL(boundaryURL);
    await touch.getByRole("button", { name: "Close photo viewer" }).tap();
    const retryID = (await cells.last().getAttribute("data-asset"))!;
    const standalone = new URL(await run("web", "--no-browser"));
    standalone.pathname = "/photos";
    standalone.hash += `&photo=${retryID}`;
    // A fresh tab, because leaving the used one sometimes brings its old page back.
    await touch.close();
    touch = await touchContext.newPage();
    touch.setDefaultTimeout(15_000);
    await silencePhotoEvents(touch);
    // The viewer retries on its own refreshes, so keep failing until Retry.
    let failFit = true;
    await touch.route(`**/api/v1/photos/assets/${retryID}/preview`, async (route) =>
      failFit && route.request().postDataJSON().size === "fit"
        ? route.abort("failed")
        : route.continue(),
    );
    await touch.goto(standalone.href);
    await expect(touch.getByRole("button", { name: "Retry preview" })).toBeVisible();
    await expect
      .poll(() =>
        touch
          .locator(".photo-viewport img")
          .evaluate((image) => (image as HTMLImageElement).naturalWidth),
      )
      .toBeGreaterThan(0);
    await touch.screenshot({
      path: path.join(output!, "web-photo-loupe-fit-retry-400-dark.png"),
      animations: "disabled",
    });
    failFit = false;
    await touch.getByRole("button", { name: "Retry preview" }).tap();
    await expect(touch.getByText("Fit preview", { exact: true })).toBeVisible({ timeout: 60_000 });
    const standaloneURL = touch.url();
    await swipe(1);
    await expect(touch).toHaveURL(standaloneURL);
    await touch.screenshot({
      path: path.join(output!, "web-photo-loupe-touch-400-dark.png"),
      animations: "disabled",
    });
    const terminal = new URL(await run("web", "--no-browser"));
    terminal.pathname = "/photos";
    terminal.hash += `&photo=${terminalID}`;
    await touch.goto("about:blank");
    await touch.goto(terminal.href);
    await expect(touch.getByText("No preview", { exact: true })).toBeVisible({ timeout: 60_000 });
    await expect(touch.getByRole("button", { name: "Retry preview" })).toHaveCount(0);
    await touch.screenshot({
      path: path.join(output!, "web-photo-loupe-unavailable-400-dark.png"),
      animations: "disabled",
    });
    await touchContext.close();
    const displayURL = new URL(await run("web", "--no-browser"));
    displayURL.pathname = "/photos";
    await page.goto("about:blank");
    const displayListing = page.waitForResponse(
      (response) => response.url().endsWith("/photos/assets/query") && response.ok(),
    );
    // A late refresh would pick up the display change below and take away "Reload photo".
    await openAndRefresh(page, displayURL.href);
    const displayRows = (await (await displayListing).json()).items,
      oldDisplay = displayRows[0],
      newDisplay = displayRows[2];
    await run("photos", "assets", "detach", newDisplay.asset_id, newDisplay.display_file_id);
    const attached = JSON.parse(
      await run(
        "photos",
        "assets",
        "attach",
        oldDisplay.asset_id,
        `id:${newDisplay.node_id}`,
        "--role",
        "image",
      ),
    );
    const newFile = attached.files.find(
      (file: { node_id: number }) => file.node_id === newDisplay.node_id,
    ).id;
    await run("photos", "assets", "display", oldDisplay.asset_id, oldDisplay.display_file_id);
    const displayCell = scroll.locator(`[data-asset="${oldDisplay.asset_id}"] .photo-image`);
    await expect(scroll.locator("img").first()).toBeVisible();
    await scroll.locator("[data-asset]").nth(1).getByRole("checkbox").click();
    await displayCell.press("Enter");
    await expect(page.getByText("Fit preview", { exact: true })).toBeVisible({ timeout: 60_000 });
    const shownURL = await page.locator(".photo-viewport img").getAttribute("src"),
      shownLocation = page.url();
    const originalRequests: import("@playwright/test").Request[] = [];
    page.on("request", (request) => {
      if (request.url().includes("web-download")) originalRequests.push(request);
    });
    await run("photos", "assets", "display", oldDisplay.asset_id, newFile);
    await page.getByRole("button", { name: "View original", exact: true }).click();
    await expect(page.getByRole("button", { name: "Reload photo" })).toBeVisible();
    await expect(page.locator(".caption strong")).toHaveText(oldDisplay.name);
    await expect(page.locator(".photo-viewport img")).toHaveAttribute("src", shownURL!);
    expect(originalRequests).toHaveLength(0);
    await expect(page).toHaveURL(shownLocation);
    await page.screenshot({
      path: path.join(output!, "web-photo-loupe-display-change-400-dark.png"),
      animations: "disabled",
    });
    await page.getByRole("button", { name: "Reload photo" }).click();
    await expect(page.locator(".caption strong")).toHaveText(newDisplay.name);
    await expect(page.getByText("Fit preview", { exact: true })).toBeVisible({ timeout: 60_000 });
    await page.getByRole("button", { name: "View original", exact: true }).click();
    await expect(page.getByText("Original", { exact: true })).toBeVisible({ timeout: 60_000 });
    expect(
      originalRequests.find((request) => request.method() === "POST")!.postDataJSON().node_id,
    ).toBe(newDisplay.node_id);
    await page.keyboard.press("Escape");
    await expect(displayCell).toBeFocused();
    await expect(page.getByText("1 selected photo", { exact: true })).toBeVisible();
    expect(errors).toEqual([]);
  } finally {
    if (process.env.DOCBANK_KEEP_PHOTO_PREVIEW) {
      const previewURL = new URL(await run("web", "--no-browser"));
      previewURL.pathname = "/photos";
      previewURL.hash += `&photo=${assetID}`;
      await writeFile(
        path.join(output!, "loupe-preview.json"),
        JSON.stringify({ url: previewURL.href, workspace, binary }, null, 2),
      );
    } else {
      await run("daemon", "stop");
      await rm(workspace, { recursive: true, force: true, maxRetries: 10, retryDelay: 500 });
    }
  }
});

// Photos reads its timeline and list again about a second after it opens. This waits for that
// second list read, so it cannot overtake whatever the test stages next. The timeline read marks
// where it starts; the app may cancel that one, so nothing waits for it to finish.
async function openAndRefresh(page: Page, url: string) {
  let timelines = 0;
  const refresh = new Set<import("@playwright/test").Request>();
  const collect = (request: import("@playwright/test").Request) => {
    if (request.url().endsWith("/photos/assets/timeline")) timelines++;
    if (timelines > 1) refresh.add(request);
  };
  page.on("request", collect);
  const listed = page.waitForEvent("requestfinished", {
    predicate: (request) => refresh.has(request) && request.url().endsWith("/photos/assets/query"),
    timeout: 60_000,
  });
  await page.goto(url);
  await listed;
  page.off("request", collect);
}

const pendingPhotoRequests = new WeakMap<Page, Set<import("@playwright/test").Request>>();

test.beforeEach(({ page }) => {
  const pending = new Set<import("@playwright/test").Request>();
  pendingPhotoRequests.set(page, pending);
  page.on("request", (request) => {
    // A new document drops the old one's requests, which may never report an end.
    if (request.isNavigationRequest() && request.frame() === page.mainFrame()) pending.clear();
    if (request.url().includes("/api/v1/photos/assets/")) pending.add(request);
  });
  page.on("framenavigated", (frame) => {
    if (frame === page.mainFrame() && frame.url() === "about:blank") pending.clear();
  });
  page.on("requestfinished", (request) => pending.delete(request));
  page.on("requestfailed", (request) => pending.delete(request));
});

// The event stream stays open, so Playwright's "networkidle" never arrives. This waits until every
// photo request has ended and half a second passes without a new one.
async function waitForPhotoRequests(page: Page) {
  const pending = pendingPhotoRequests.get(page)!;
  await expect
    .poll(
      async () => {
        const started = await page
          .waitForRequest(/\/api\/v1\/photos\/assets\//, { timeout: 500 })
          .then(
            () => true,
            () => false,
          );
        return !started && pending.size === 0;
      },
      { timeout: 60_000 },
    )
    .toBe(true);
  await expect(page.getByText("Loading preview", { exact: true })).toHaveCount(0, {
    timeout: 60_000,
  });
}

// Keeps lists still while a test stages a failed or outdated one, or counts list requests: building
// a preview or replacing a file announces a change, and the live refresh that follows repairs the
// list. photo-tabs.screenshot.ts covers the event stream.
async function silencePhotoEvents(page: Page) {
  await page.addInitScript(() => {
    const fetcher = window.fetch.bind(window);
    window.fetch = async (input, init) => {
      if (!String(input instanceof Request ? input.url : input).endsWith("/api/v1/photos/events"))
        return fetcher(input, init);
      let beat: ReturnType<typeof setInterval>;
      return new Response(
        new ReadableStream({
          start: (stream) => {
            beat = setInterval(() => stream.enqueue(new TextEncoder().encode(":\n\n")), 10_000);
          },
          cancel: () => clearInterval(beat),
        }),
      );
    };
  });
}

async function expectToolbarContained(page: Page) {
  await expect
    .poll(() =>
      page.locator(".photo-bar").evaluate((element) => {
        const crumbs = element.querySelector(".photo-crumbs")!.getBoundingClientRect();
        const actions = element.querySelector(".toolbar-actions")!;
        const row = actions.getBoundingClientRect();
        const controls = [...actions.children].map((control) => control.getBoundingClientRect());
        const gap = Number.parseFloat(getComputedStyle(actions).gap);
        return (
          row.top >= crumbs.bottom &&
          row.right <= innerWidth &&
          document.documentElement.scrollWidth === innerWidth &&
          controls.every((control) => control.top >= row.top && control.bottom <= row.bottom) &&
          actions.scrollWidth === actions.clientWidth &&
          controls.every(
            (control, index) =>
              control.left >= row.left &&
              control.right <= row.right &&
              (index === 0 ||
                (control.top >= controls[index - 1].bottom
                  ? control.top - controls[index - 1].bottom >= gap
                  : control.left - controls[index - 1].right >= gap)),
          )
        );
      }),
    )
    .toBe(true);
}

test("compact photo actions wrap with full labels and normal gaps", async ({ page }) => {
  test.setTimeout(300_000);
  await withPhotoFixture(400, "compact-layout", async (run) => {
    const url = new URL(await run("web", "--no-browser"));
    url.pathname = "/photos";
    await page.goto(url.href);
    await expect(page.locator(".photo-cell img").first()).toBeVisible();
    const actions = page.locator(".photo-bar .toolbar-actions");
    await expect(actions.locator(":scope > span[title]")).toHaveText("400 photos");
    for (const [scope, width] of [
      ["library", 400],
      ["library", 320],
      ["album", 400],
    ] as const) {
      if (scope === "album") {
        await page.setViewportSize({ width: 1440, height: 960 });
        await page
          .getByRole("navigation", { name: "Docbank navigation" })
          .getByRole("button", { name: /^Paris walks/ })
          .click();
        await expect(page.getByRole("heading", { name: "Paris walks", exact: true })).toBeVisible();
        await expect(
          actions.getByRole("button", { name: "Star album", exact: true }),
        ).toBeVisible();
      }
      await page.setViewportSize({ width, height: 800 });
      await page.evaluate(() => document.fonts.ready);
      await expectToolbarContained(page);
      await page.screenshot({
        path: path.join(output!, `wrap-${scope}-${width}.png`),
        animations: "disabled",
      });
      for (const control of await actions.locator("button").all()) {
        await expect(control).toBeInViewport();
        expect(
          await control.evaluate((element) => {
            const bounds = element.getBoundingClientRect();
            const label = element.querySelector(".kit-select-dropdown__value") ?? element;
            const range = document.createRange();
            range.selectNodeContents(label);
            const text = range.getBoundingClientRect();
            return (
              bounds.left >= 0 &&
              bounds.right <= innerWidth &&
              text.left > bounds.left &&
              text.right < bounds.right
            );
          }),
        ).toBe(true);
      }
      await page.getByRole("button", { name: "More photo actions" }).click();
      await expect(page.getByRole("menuitem", { name: "Cull", exact: true })).toBeVisible();
      await page.keyboard.press("Escape");
    }
  });
});

test("photo layout keeps search and actions above Library with date navigation", async ({
  page,
}) => {
  test.setTimeout(300_000);
  page.setDefaultTimeout(15_000);
  await withPhotoFixture(10000, "layout", async (run) => {
    const url = new URL(await run("web", "--no-browser"));
    url.pathname = "/photos";
    await page.goto(url.href);
    const capture = async (name: string) => {
      await expect(page.locator(".photo-cell img").first()).toBeVisible();
      await waitForPhotoRequests(page);
      await expect(page.locator(".photo-facets .photo-loading")).toHaveCount(0);
      await page.evaluate(() => document.fonts.ready);
      await page.screenshot({
        path: path.join(output!, `layout-${name}.png`),
        animations: "disabled",
      });
    };
    const expectCompactActions = async () => {
      const actions = page.locator(".photo-bar .toolbar-actions");
      await expectToolbarContained(page);
      await expect
        .poll(() =>
          page.locator(".photo-crumbs").evaluate((element) => {
            const crumbs = element.getBoundingClientRect();
            const titles = [...element.children].map((item) => item.getBoundingClientRect());
            return crumbs.height <= Math.max(...titles.map((item) => item.height)) + 1;
          }),
        )
        .toBe(true);
      const count = actions.locator(":scope > span[title]");
      await expect(count).toHaveAttribute("title", (await count.textContent())!);
      expect(
        await count.evaluate((element) => {
          const value = element.querySelector(".photo-count-value")!;
          const range = document.createRange();
          range.selectNodeContents(value);
          const text = range.getBoundingClientRect();
          const bounds = value.getBoundingClientRect();
          return bounds.width >= text.width && bounds.right <= innerWidth;
        }),
      ).toBe(true);
      await expect(actions.getByRole("combobox", { name: /^Grid density/ })).toHaveCount(0);
      for (const control of await actions.locator("button").all()) {
        await expect(control).toBeInViewport();
        expect(
          await control.evaluate((element) => {
            const bounds = element.getBoundingClientRect();
            return bounds.left >= 0 && bounds.right <= innerWidth;
          }),
        ).toBe(true);
      }
      const sort = actions.getByRole("combobox", { name: /^Sort photos/ });
      await expect(sort).toBeEnabled();
      expect(
        await sort.locator(".kit-select-dropdown__value").evaluate((element) => {
          const label = document.createRange();
          label.selectNodeContents(element);
          const bounds = label.getBoundingClientRect();
          const trigger = element.closest("button")!.getBoundingClientRect();
          return bounds.left >= trigger.left && bounds.right <= trigger.right;
        }),
      ).toBe(true);
      await sort.click();
      await expect(page.getByRole("option", { selected: true })).toBeVisible();
      await page.keyboard.press("Escape");
    };
    await expect(page.locator(".photo-cell img").first()).toBeVisible();
    await expect(page.getByRole("searchbox", { name: "Search photos" })).toBeVisible();
    await expect(page.locator(".photo-facets")).toHaveCount(0);
    const rail = page.getByRole("navigation", { name: "Timeline" });
    await rail.getByRole("button", { name: /^2024, / }).click();
    await expect(rail.locator(".rail-group.open .rail-year")).toContainText("2024");
    await expect(rail.locator(".rail-foot")).toContainText("undated");
    await capture("library-1440");
    await page.setViewportSize({ width: 320, height: 800 });
    await capture("library-320");
    const count = page.locator(".photo-bar .toolbar-actions > span[title]");
    expect(
      await count.evaluate((element) => {
        const value = element.firstElementChild ?? element;
        const range = document.createRange();
        range.selectNodeContents(value);
        const text = range.getBoundingClientRect();
        const bounds = value.getBoundingClientRect();
        return text.width > 0 && bounds.width >= text.width && bounds.right <= innerWidth;
      }),
    ).toBe(true);
    await page.getByRole("button", { name: "Filters", exact: true }).click();
    await capture("filters-320");
    await page.getByRole("button", { name: "Filters", exact: true }).click();
    await page.setViewportSize({ width: 400, height: 800 });
    await capture("library-400");
    const bar = page.locator(".photo-bar");
    await expect
      .poll(() =>
        bar.evaluate((element) => {
          const crumbs = element.querySelector(".photo-crumbs")!.getBoundingClientRect();
          const actions = element.querySelector(".toolbar-actions")!.getBoundingClientRect();
          const controls = [...element.querySelectorAll(".toolbar-actions > *")].map((item) =>
            item.getBoundingClientRect(),
          );
          return (
            element.getBoundingClientRect().right <= innerWidth &&
            actions.top >= crumbs.bottom &&
            actions.right <= innerWidth &&
            controls.every((item) => item.left >= actions.left && item.right <= actions.right)
          );
        }),
      )
      .toBe(true);
    await expectCompactActions();
    await page.getByRole("combobox", { name: /^Jump to date/ }).click();
    await expect(page.getByRole("option", { name: /undated/ })).toBeDisabled();
    await capture("jump-open-400");
    await page.keyboard.press("Escape");
    await expect(page.getByRole("combobox", { name: /^Group photos/ })).toHaveCount(0);
    await capture("library-400");
    await page.getByRole("button", { name: "More photo actions" }).click();
    await expect(page.getByRole("menuitem", { name: "Cull", exact: true })).toBeVisible();
    await expect(page.getByRole("menuitemradio", { name: "Months", exact: true })).toBeVisible();
    await expect(
      page.getByRole("menuitemradio", { name: "Comfortable", exact: true }),
    ).toBeVisible();
    await capture("menu-400");
    await page.keyboard.press("Escape");
    await page.setViewportSize({ width: 1440, height: 960 });
    await page.getByRole("button", { name: "Filters", exact: true }).click();
    await capture("filters-1440");
    await page.setViewportSize({ width: 400, height: 800 });
    await expectCompactActions();
    await capture("filters-400");
    await page.setViewportSize({ width: 1440, height: 960 });
    await page.getByRole("button", { name: "Filters", exact: true }).click();
    await page.locator(".photo-cell input[type=checkbox]").nth(0).check();
    await page.locator(".photo-cell input[type=checkbox]").nth(1).check();
    await expect(page.getByRole("button", { name: "Compare", exact: true })).toBeEnabled();
    await expect(bar.getByRole("button", { name: "Compare", exact: true })).toHaveCount(0);
    await capture("selection-1440");
    await page
      .getByRole("navigation", { name: "Docbank navigation" })
      .getByRole("button", { name: /^Paris walks/ })
      .click();
    await expect(page.getByRole("heading", { name: "Paris walks", exact: true })).toBeVisible();
    // Library search stays in the top bar on albums.
    await expect(page.getByRole("searchbox", { name: "Search photos" })).toBeVisible();
    await expect(page.locator(".photo-cell img").first()).toBeVisible();
    await expect(page.getByRole("combobox", { name: /^Sort photos/ })).toContainText("Added");
    await expect(rail.getByRole("button", { name: /^2024, / })).toBeDisabled();
    await page.getByRole("combobox", { name: /^Sort photos/ }).click();
    await page.getByRole("option", { name: "Captured", exact: true }).click();
    await rail.getByRole("button", { name: /^2024, / }).click();
    await expect(page.getByRole("combobox", { name: /^Sort photos/ })).toContainText("Captured");
    await expect(page.locator('[data-month^="2024"]').first()).toBeInViewport();
    await capture("album-1440");
    await page.setViewportSize({ width: 400, height: 800 });
    await expectCompactActions();
    await capture("album-400");
    await page.setViewportSize({ width: 1440, height: 960 });
    await page.getByRole("button", { name: "Library", exact: true }).click();
    await page.getByRole("button", { name: "Clear selection", exact: true }).click();
    await expect(rail.locator(".rail-year").first()).toBeVisible();
    await capture("timeline-1440");
    await page.setViewportSize({ width: 400, height: 800 });
    await page.getByRole("combobox", { name: /^Jump to date/ }).click();
    await page.getByRole("option", { name: /^Dec 2025 ·/ }).click();
    await expect(page.getByRole("combobox", { name: "Jump to date: Dec 2025" })).toBeVisible();
    await expect(bar.locator(".toolbar-actions > span[title]")).toHaveText("10,000 photos");
    await expectCompactActions();
    await capture("library-month-400");
  });
});
