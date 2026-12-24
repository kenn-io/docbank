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
  let location = "";
  const respond: RequestListener = (_, response) => {
    if (location) {
      response.writeHead(302, { Location: location });
      response.end();
      return;
    }
    response.writeHead(status, { "Content-Type": "text/html; charset=utf-8", ...headers });
    response.end(body);
  };
  const upgrading = page.getByRole("heading", { name: "Upgrading your vault" });
  const stopped = page.getByRole("heading", { name: "Can't reach Docbank" });
  const failure = page.getByRole("heading", { name: "Docbank couldn't finish starting" });
  const signIn = page.getByRole("heading", { name: "Sign in" });
  const login = await serve(0, (_, response) => {
    response.writeHead(200, { "Content-Type": "text/html; charset=utf-8" });
    response.end("<!doctype html><h1>Sign in</h1>");
  });
  let server: Server | undefined;
  try {
    server = await serve(0, respond);
    const address = server.address();
    if (!address || typeof address === "string") throw new Error("missing listener address");
    await page.goto(`${origin(server)}/#view=trash`);
    await expect(upgrading).toBeVisible();

    await stop(server);
    await expect(stopped).toBeVisible();

    server = await serve(address.port, respond);
    await expect(upgrading).toBeVisible();

    headers = {};
    await expect(stopped).toBeVisible();

    headers = { "Retry-After": "2" };
    await expect(upgrading).toBeVisible();

    headers = { "Content-Type": "application/problem+json" };
    body = '{"status":503,"code":"vault_upgrade_failed"}';
    await expect(failure).toBeVisible();

    await stop(server);
    // The second failed check starts after the page has handled the first.
    await page.waitForEvent("requestfailed");
    await page.waitForEvent("requestfailed");
    await expect(failure).toBeVisible();
    await expect(stopped).toBeHidden();

    status = 200;
    headers = {};
    body = "<!doctype html><h1>Sign in</h1>";
    server = await serve(address.port, respond);
    await expect(signIn).toBeVisible();
    expect(new URL(page.url()).hash).toBe("#view=trash");

    // Another origin's sign-in page, as behind a login proxy.
    status = 503;
    headers = { "Retry-After": "2" };
    body = upgradingPage;
    await page.reload();
    await expect(upgrading).toBeVisible();
    location = origin(login);
    await expect(signIn).toBeVisible();
  } finally {
    if (server) await stop(server);
    await stop(login);
  }
});
