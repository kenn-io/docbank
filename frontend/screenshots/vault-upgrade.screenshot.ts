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

function listenerPort(server: Server): number {
  const address = server.address();
  if (!address || typeof address === "string") throw new Error("missing listener address");
  return address.port;
}

function stop(server: Server): Promise<void> {
  return new Promise((resolve) => {
    server.close(() => resolve());
    server.closeAllConnections();
  });
}

test("the upgrade page outlasts a stopped daemon and opens the app", async ({ page }) => {
  const upgradingPage = await readUpgradingPage();
  const upgradingHeaders = { "Retry-After": "2", "Docbank-Upgrading": "true" };
  let status = 503;
  let headers: Record<string, string> = upgradingHeaders;
  let body = upgradingPage;
  let location = "";
  let hang = false;
  const respond: RequestListener = (_, response) => {
    if (hang) return;
    if (location) {
      response.writeHead(302, { Location: location });
      response.end();
      return;
    }
    response.writeHead(status, { "Content-Type": "text/html; charset=utf-8", ...headers });
    response.end(body);
  };
  const upgrading = page.getByRole("heading", { name: "Upgrading your vault" });
  const stopped = page.getByRole("heading", { name: "Upgrade may have been interrupted" });
  const signIn = page.getByRole("heading", { name: "Sign in" });
  const login = await serve(0, (_, response) => {
    response.writeHead(200, { "Content-Type": "text/html; charset=utf-8" });
    response.end("<!doctype html><h1>Sign in</h1>");
  });
  // The open tab has to notice by itself: nothing here reloads it.
  const finishUpgrade = async () => {
    status = 200;
    headers = {};
    body = "<!doctype html><h1>Sign in</h1>";
    await expect(signIn).toBeVisible();
  };
  let server: Server | undefined;
  try {
    server = await serve(0, respond);
    const port = listenerPort(server);
    await page.goto(`http://127.0.0.1:${port}/#view=trash`);
    await expect(upgrading).toBeVisible();

    await stop(server);
    await expect(stopped).toBeVisible();
    const advice = page.getByRole("paragraph").filter({ visible: true });
    await expect(advice).toContainText("If the upgrade failed, the daemon logs may say why.");
    await expect(advice).toContainText(
      "If Docbank isn't running, run docbank web on the computer it runs on",
    );
    await expect(advice).toContainText("If Docbank comes back at this address, it opens here.");

    // A restarting container answers as an upgrade before it fails again.
    server = await serve(port, respond);
    const answered = () => page.waitForResponse((r) => r.status() === 503);
    for (let i = 0; i < 2; i++) await (await answered()).finished();
    await expect(stopped).toBeVisible();
    await expect(upgrading).toBeHidden();

    // A later upgrade that finishes still opens the app.
    await finishUpgrade();
    expect(new URL(page.url()).hash).toBe("#view=trash");

    const showUpgrading = async () => {
      status = 503;
      headers = upgradingHeaders;
      body = upgradingPage;
      await page.reload();
      await expect(upgrading).toBeVisible();
    };

    // A reverse proxy answering for a stopped Docbank may also send Retry-After,
    // and let the browser cache its 503.
    await showUpgrading();
    headers = { "Retry-After": "120", "Cache-Control": "max-age=120" };
    await expect(stopped).toBeVisible();
    await finishUpgrade();

    // No response headers: the page has to give up on the request itself.
    await showUpgrading();
    hang = true;
    await expect(stopped).toBeVisible({ timeout: 20_000 });
    hang = false;
    await finishUpgrade();

    // A sign-in proxy that refuses the check instead of redirecting it.
    for (const refusal of [401, 403]) {
      await showUpgrading();
      status = refusal;
      headers = {};
      body = "<!doctype html><h1>Sign in</h1>";
      await expect(signIn).toBeVisible();
    }

    // Another origin's sign-in page, as behind a login proxy.
    await showUpgrading();
    location = `http://127.0.0.1:${listenerPort(login)}`;
    await expect(signIn).toBeVisible();
  } finally {
    if (server) await stop(server);
    await stop(login);
  }
});
