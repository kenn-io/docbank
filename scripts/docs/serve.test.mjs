import assert from "node:assert/strict";
import diagnostics from "node:diagnostics_channel";
import { once } from "node:events";
import { mkdir, mkdtemp, open, rm, writeFile } from "node:fs/promises";
import http from "node:http";
import { tmpdir } from "node:os";
import path from "node:path";
import test from "node:test";

import { createRebuildQueue, startDocsServer } from "./serve.mjs";


async function write(root, relative, contents) {
  const destination = path.join(root, relative);
  await mkdir(path.dirname(destination), { recursive: true });
  await writeFile(destination, contents);
}


async function fixture(t) {
  const repoRoot = await mkdtemp(path.join(tmpdir(), "docbank-docs-server-"));
  t.after(() => rm(repoRoot, { recursive: true, force: true }));
  for (const [relative, contents] of Object.entries({
    "site/index.html": "<h1>Product</h1>",
    "site/guide/index.html": "<h1>Guide</h1>",
    "site/guide.md": "# Guide\n",
    "site/docs/index.html": "<h1>Docs</h1>",
    "site/docs/setup/index.html": "<h1>Setup</h1>",
    "site/docs/setup.md": "# Setup\n",
    "site/styles/site.css": "body { color: white; }\n",
    "site/fonts/Inter-Regular.woff2": "font fixture",
    "site/assets/generated/capture.png": "png fixture",
  })) {
    await write(repoRoot, relative, contents);
  }
  return repoRoot;
}


function rawRequest(port, requestPath) {
  return new Promise((resolve, reject) => {
    const request = http.get({ host: "127.0.0.1", port, path: requestPath }, (response) => {
      response.resume();
      response.once("end", () => resolve(response.statusCode));
    });
    request.once("error", reject);
  });
}


test("serves every public tier and asset type from one origin", async (t) => {
  const repoRoot = await fixture(t);
  const server = await startDocsServer({
    repoRoot,
    host: "127.0.0.1",
    port: 0,
    build: async () => {},
    watch: false,
  });
  t.after(() => server.close());

  for (const [route, contentType, body] of [
    ["/", "text/html; charset=utf-8", "Product"],
    ["/guide/", "text/html; charset=utf-8", "Guide"],
    ["/guide.md", "text/markdown; charset=utf-8", "# Guide"],
    ["/docs/", "text/html; charset=utf-8", "Docs"],
    ["/docs/setup/", "text/html; charset=utf-8", "Setup"],
    ["/docs/setup.md", "text/markdown; charset=utf-8", "# Setup"],
    ["/styles/site.css", "text/css; charset=utf-8", "body"],
    ["/fonts/Inter-Regular.woff2", "font/woff2", "font fixture"],
    ["/assets/generated/capture.png", "image/png", "png fixture"],
  ]) {
    const response = await fetch(new URL(route, server.url));
    assert.equal(response.status, 200, route);
    assert.equal(response.headers.get("content-type"), contentType, route);
    assert.match(await response.text(), new RegExp(body), route);
  }
});


test("rejects traversal outside the generated site", async (t) => {
  const repoRoot = await fixture(t);
  await write(repoRoot, "AGENTS.md", "private instructions\n");
  const server = await startDocsServer({
    repoRoot,
    host: "127.0.0.1",
    port: 0,
    build: async () => {},
    watch: false,
  });
  t.after(() => server.close());

  assert.equal(await rawRequest(server.port, "/../AGENTS.md"), 404);
  assert.equal(await rawRequest(server.port, "/%2e%2e/AGENTS.md"), 404);
  assert.equal(await rawRequest(server.port, "/%00"), 404);
});


test("keeps serving when a file disappears or cannot be opened after stat", async (t) => {
  const repoRoot = await fixture(t);
  const server = await startDocsServer({
    repoRoot,
    host: "127.0.0.1",
    port: 0,
    build: async () => {},
    watch: false,
    logger: { log() {}, error() {} },
  });
  t.after(() => server.close());

  const unreadable = path.join(repoRoot, "site", "unreadable.txt");
  await writeFile(unreadable, "secret\n", { mode: 0o000 });
  if (process.getuid?.() !== 0) {
    assert.equal(await rawRequest(server.port, "/unreadable.txt"), 500);
  }
  await rm(unreadable, { force: true });
  assert.equal(await rawRequest(server.port, "/unreadable.txt"), 404);
  assert.equal(await rawRequest(server.port, "/"), 200);
});


test("closes the file when a client drops a download", { timeout: 10_000 }, async (t) => {
  const repoRoot = await fixture(t);
  await write(repoRoot, "site/large.txt", Buffer.alloc(32 * 1024 * 1024));
  const errors = [];
  const server = await startDocsServer({
    repoRoot,
    host: "127.0.0.1",
    port: 0,
    build: async () => {},
    watch: false,
    logger: { log() {}, error: (error) => errors.push(error) },
  });
  t.after(() => server.close());

  const probe = await open(path.join(repoRoot, "site", "index.html"));
  const streams = t.mock.method(Object.getPrototypeOf(probe), "createReadStream").mock;
  await probe.close();

  const request = http.get({ host: "127.0.0.1", port: server.port, path: "/large.txt" });
  await once(request, "response");
  const stream = streams.calls[0].result;
  const closed = new Promise((resolve) => stream.once("close", resolve));
  request.destroy();
  await closed;

  assert.deepEqual(errors, []);
  assert.equal(await rawRequest(server.port, "/"), 200);
});


test("closes the file when a client leaves before sending starts", { timeout: 10_000 }, async (t) => {
  const repoRoot = await fixture(t);
  const errors = [];
  const server = await startDocsServer({
    repoRoot,
    host: "127.0.0.1",
    port: 0,
    build: async () => {},
    watch: false,
    logger: { log() {}, error: (error) => errors.push(error) },
  });
  t.after(() => server.close());

  const probe = await open(path.join(repoRoot, "site", "index.html"));
  const prototype = Object.getPrototypeOf(probe);
  const { stat } = prototype;
  await probe.close();

  let response;
  const capture = (message) => {
    response = message.response;
  };
  diagnostics.subscribe("http.server.request.start", capture);
  t.after(() => diagnostics.unsubscribe("http.server.request.start", capture));

  let request;
  let reachedStat;
  const fileClosed = new Promise((resolve) => {
    reachedStat = (handle) => handle.once("close", resolve);
  });
  const statMock = t.mock.method(prototype, "stat", async function () {
    reachedStat(this);
    const gone = once(response, "close");
    request.destroy();
    await gone;
    return stat.call(this);
  });
  request = http.get({ host: "127.0.0.1", port: server.port, path: "/guide.md" });
  request.on("error", () => {});
  await fileClosed;
  statMock.mock.restore();

  assert.deepEqual(errors, []);
  assert.equal(await rawRequest(server.port, "/"), 200);
});


test("ignores the docs build's own temporary entries", async (t) => {
  const repoRoot = await fixture(t);
  const listeners = new Map();
  let builds = 0;
  const server = await startDocsServer({
    repoRoot,
    host: "127.0.0.1",
    port: 0,
    build: async () => {
      builds += 1;
    },
    watchFactory: (source, _options, listener) => {
      listeners.set(path.basename(source), listener);
      return { close() {} };
    },
    logger: { log() {}, error() {} },
  });
  t.after(() => server.close());
  assert.equal(builds, 1);

  const docs = listeners.get("docs");
  for (const generated of [
    "zensical-site.Ab12Cd/index.html",
    "zensical-public-docs.Ab12Cd/tour.md",
    ".zensical-build.Ab12Cd.toml",
    "site/index.html",
    ".venv/lib/python",
  ]) {
    docs("rename", generated);
  }
  await new Promise((resolve) => setTimeout(resolve, 300));
  assert.equal(builds, 1);

  docs("change", "tour.md");
  await new Promise((resolve) => setTimeout(resolve, 300));
  assert.equal(builds, 2);
});


test("coalesces file events into one queued rebuild", async () => {
  let calls = 0;
  let finishFirst;
  const firstBuild = new Promise((resolve) => {
    finishFirst = resolve;
  });
  const errors = [];
  const queue = createRebuildQueue({
    debounceMs: 5,
    build: async () => {
      calls += 1;
      if (calls === 1) await firstBuild;
    },
    onError: (error) => errors.push(error),
  });

  queue.request();
  await queue.idle({ waitForRunning: false });
  assert.equal(calls, 1);

  queue.request();
  queue.request();
  queue.request();
  finishFirst();
  await queue.idle();

  assert.equal(calls, 2);
  assert.deepEqual(errors, []);
  queue.close();
});


test("keeps the queue usable after a failed rebuild", async () => {
  let calls = 0;
  const errors = [];
  const queue = createRebuildQueue({
    debounceMs: 1,
    build: async () => {
      calls += 1;
      if (calls === 1) throw new Error("fixture build failed");
    },
    onError: (error) => errors.push(error.message),
  });

  queue.request();
  await queue.idle();
  queue.request();
  await queue.idle();

  assert.equal(calls, 2);
  assert.deepEqual(errors, ["fixture build failed"]);
  queue.close();
});
