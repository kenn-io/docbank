import { expect, test } from "./fixed-inputs";
import { readFile } from "node:fs/promises";
import { createServer, type RequestListener, type Server } from "node:http";
import path from "node:path";

const source = path.resolve(import.meta.dirname, "../../internal/api/startup_server.go");

// Stands in for the daemon at one address, so it can stop and start again there.
async function serve(port: number, respond: RequestListener): Promise<Server> {
  const server = createServer(respond);
  await new Promise<void>((resolve, reject) => {
    server.once("error", reject);
    server.listen(port, "127.0.0.1", resolve);
  });
  return server;
}

async function readUpgradingPage(): Promise<string> {
  return (await readFile(source, "utf8")).match(/const upgradingPage = `([^`]*)`/)![1]!;
}

function origin(server: Server): string {
  const address = server.address();
  if (!address || typeof address === "string") throw new Error("missing listener address");
  return `http://127.0.0.1:${address.port}`;
}

function stop(server: Server): Promise<void> {
  return new Promise((resolve) => {
    server.close(() => resolve());
    server.closeAllConnections();
  });
}

test("the upgrade page outlasts a stopped daemon and opens the app", async ({ page }) => {
  const upgradingPage = await readUpgradingPage();
  let status = 503;
  let headers: Record<string, string> = { "Retry-After": "2" };
  let body = upgradingPage;
  const respond: RequestListener = (_, response) => {
    response.writeHead(status, { "Content-Type": "text/html; charset=utf-8", ...headers });
    response.end(body);
  };
  const upgrading = page.getByRole("heading", { name: "Upgrading your vault" });
  const stopped = page.getByRole("heading", { name: "Can't reach Docbank" });
  let server = await serve(0, respond);
  try {
    const address = server.address();
    if (!address || typeof address === "string") throw new Error("missing listener address");
    await page.goto(`http://127.0.0.1:${address.port}/#view=trash`);
    await expect(upgrading).toBeVisible();

    await stop(server);
    await expect(stopped).toBeVisible();

    server = await serve(address.port, respond);
    await expect(upgrading).toBeVisible();

    headers = {};
    await expect(stopped).toBeVisible();

    status = 200;
    body = "<!doctype html><h1>Sign in</h1>";
    await expect(page.getByRole("heading", { name: "Sign in" })).toBeVisible();
    expect(new URL(page.url()).hash).toBe("#view=trash");
  } finally {
    await stop(server);
  }
});

test("the upgrade page says a confirmed failure, also after the daemon exits", async ({ page }) => {
  const upgradingPage = await readUpgradingPage();
  let failed = false;
  const server = await serve(0, (_, response) => {
    response.writeHead(
      503,
      failed
        ? { "Content-Type": "application/problem+json" }
        : { "Content-Type": "text/html; charset=utf-8", "Retry-After": "2" },
    );
    response.end(failed ? '{"status":503,"code":"vault_upgrade_failed"}' : upgradingPage);
  });
  const failure = page.getByRole("heading", { name: "Docbank couldn't finish starting" });
  try {
    await page.goto(origin(server));
    failed = true;
    await expect(failure).toBeVisible();

    await stop(server);
    // The second failed check starts after the page has handled the first.
    await page.waitForEvent("requestfailed");
    await page.waitForEvent("requestfailed");
    await expect(failure).toBeVisible();
    await expect(page.getByRole("heading", { name: "Can't reach Docbank" })).toBeHidden();
  } finally {
    await stop(server);
  }
});

test("the upgrade page follows a redirect to another origin's sign-in", async ({ page }) => {
  const upgradingPage = await readUpgradingPage();
  const login = await serve(0, (_, response) => {
    response.writeHead(200, { "Content-Type": "text/html; charset=utf-8" });
    response.end("<!doctype html><h1>Sign in</h1>");
  });
  let signedOut = false;
  const server = await serve(0, (_, response) => {
    if (signedOut) {
      response.writeHead(302, { Location: origin(login) });
      response.end();
      return;
    }
    response.writeHead(503, { "Content-Type": "text/html; charset=utf-8", "Retry-After": "2" });
    response.end(upgradingPage);
  });
  try {
    await page.goto(origin(server));
    signedOut = true;
    await expect(page.getByRole("heading", { name: "Sign in" })).toBeVisible();
  } finally {
    await stop(server);
    await stop(login);
  }
});
