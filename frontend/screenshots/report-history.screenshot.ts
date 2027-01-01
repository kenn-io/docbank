import { fixedTempDir, expect, test } from "./fixed-inputs";
import { execFile } from "node:child_process";
import { rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import path from "node:path";
import { promisify } from "node:util";
import { repository } from "./photo-fixture.js";

const exec = promisify(execFile);

test.use({
  viewport: { width: 390, height: 844 },
  deviceScaleFactor: 2,
  isMobile: true,
  hasTouch: true,
});

test("keeps report history and recovery dates readable on a phone", async ({ page }) => {
  const workspace = await fixedTempDir(path.join(tmpdir(), "docbank-report-history-"));
  const binary = process.env.DOCBANK_SCREENSHOT_BINARY ?? path.join(repository, "bin", "docbank");
  const env = {
    ...process.env,
    HOME: workspace,
    DOCBANK_HOME: path.join(workspace, "vault"),
    DOCBANK_LOCK_DIR: path.join(workspace, "locks"),
    DOCBANK_TELEMETRY_ENABLED: "0",
    KENN_NO_PROMO: "1",
  };
  const run = async (...args: string[]) =>
    (await exec(binary, args, { cwd: repository, env, timeout: 60_000 })).stdout.trim();
  try {
    const source = path.join(workspace, "report.txt");
    await writeFile(source, "Synthetic report text.\n");
    await run("add", source, "--dest", "/");
    const terms = [
      {
        number: 1,
        expression: "alpha",
        syntax: "simple",
        dates: { start: "2024-01-01", end: "2026-12-31" },
      },
      {
        number: 2,
        expression: "beta",
        syntax: "simple",
        dates: { start: "2023-01-01", end: "2023-12-31" },
      },
    ];
    await page.route("**/api/v1/search-exports?*", (route) =>
      route.fulfill({
        json: {
          items: [
            {
              request: { terms, all_documents: true },
              summary: {
                id: "a".repeat(48),
                observed_at: "2026-09-20T12:00:00Z",
                state: "complete",
              },
            },
          ],
          total: 1,
        },
      }),
    );
    await page.goto(await run("web", "--no-browser"));
    await page.getByRole("button", { name: "Open navigation" }).click();
    await page.getByRole("button", { name: "Searches", exact: true }).click();
    const details = page
      .getByRole("region", { name: "Recent reports" })
      .getByRole("listitem")
      .locator(".tool-row-wrap");
    await expect(details).toContainText("2024-01-01 to 2026-12-31");
    for (const width of [320, 390]) {
      await page.setViewportSize({ width, height: 844 });
      const layout = await details.evaluate((element) => {
        const text = element.textContent ?? "";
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
          throw new Error("Report history text was incomplete");
        };
        const dates = [...text.matchAll(/\d{4}-\d{2}-\d{2}/g)];
        const separators = [...text.matchAll(/·/g)];
        return {
          dates: dates.map((date) => ({
            date: date[0],
            lines: tops(date.index, date.index + date[0].length).length,
          })),
          separators: separators.map((dot) => {
            const before = text.slice(0, dot.index).search(/\S\s*$/);
            const after = dot.index + 1 + text.slice(dot.index + 1).search(/\S/);
            return [before, dot.index, after].map((index) => tops(index, index + 1)[0]);
          }),
        };
      });
      expect(layout.dates).toHaveLength(4);
      for (const date of layout.dates)
        expect.soft(date.lines, `${date.date} should stay on one line`).toBe(1);
      for (const [before, separator, after] of layout.separators) {
        expect.soft(separator, `a separator should not start a line at ${width}px`).toBe(before);
        expect.soft(separator, `a separator should not end a line at ${width}px`).toBe(after);
      }
    }

    const reportDocument = { node_id: 1, version_id: "v1", sha256: "a".repeat(64) };
    const candidate = {
      id: "date-1",
      document: reportDocument,
      role: "document_date",
      raw: "2026-01-15",
      source_class: "content",
      locator: { evidence_sha256: "b".repeat(64), start_byte: 0, end_byte: 10 },
    };
    await page.route("**/api/v1/search-exports", (route) =>
      route.fulfill({
        json: {
          id: "b".repeat(48),
          state: "needs_review",
          observed_at: "2026-09-20T12:00:00Z",
          terms: [terms[0]],
          unresolved_dates: 1,
          coverage: {
            scoped: 1,
            searchable: 1,
            missing_text: 0,
            incomplete_families: 0,
            fallback_dates: 0,
          },
        },
      }),
    );
    await page.route("**/api/v1/search-exports/*/dates", (route) =>
      route.fulfill({
        json: {
          members: [
            {
              document: reportDocument,
              selection: {},
              candidates_complete: true,
              candidates: [candidate],
            },
          ],
        },
      }),
    );
    await page.route("**/api/v1/search-exports/*/revisions", (route) =>
      route.fulfill({
        status: 422,
        contentType: "application/problem+json",
        body: JSON.stringify({ code: "incomplete_coverage", detail: "Incomplete coverage" }),
      }),
    );
    const searches = page.getByRole("main", { name: "Searches" });
    await searches.getByRole("button", { name: "Run report" }).click();
    await searches.getByRole("textbox", { name: "Expression for term 1" }).fill("alpha");
    await searches.getByRole("button", { name: "Create report", exact: true }).click();
    await searches.getByRole("button", { name: "Review dates" }).click();
    await searches.getByRole("radio", { name: /2026-01-15/ }).check();
    await searches.getByRole("textbox", { name: "Reason" }).fill("Checked the source");
    await searches.getByRole("button", { name: "Create report with these date choices" }).click();
    const alert = searches.getByRole("alert");
    await expect(alert).toContainText("2024-01-01 to 2026-12-31");
    for (const width of [320, 390]) {
      await page.setViewportSize({ width, height: 844 });
      const dates = await alert.evaluate((element) => {
        const text = element.textContent ?? "";
        return [...text.matchAll(/\d{4}-\d{2}-\d{2}/g)].map((date) => {
          const walker = document.createTreeWalker(element, NodeFilter.SHOW_TEXT);
          const range = document.createRange();
          let offset = 0;
          let started = false;
          while (walker.nextNode()) {
            const node = walker.currentNode;
            const end = offset + (node.textContent?.length ?? 0);
            if (!started && date.index < end) {
              range.setStart(node, date.index - offset);
              started = true;
            }
            if (started && date.index + date[0].length <= end) {
              range.setEnd(node, date.index + date[0].length - offset);
              return {
                date: date[0],
                lines: new Set([...range.getClientRects()].map((rect) => Math.round(rect.top)))
                  .size,
              };
            }
            offset = end;
          }
          throw new Error("Recovery message date was incomplete");
        });
      });
      expect(dates).toHaveLength(2);
      for (const date of dates)
        expect.soft(date.lines, `${date.date} should stay on one line at ${width}px`).toBe(1);
    }
  } finally {
    try {
      await run("daemon", "stop");
    } finally {
      await rm(workspace, { recursive: true, force: true });
    }
  }
});
