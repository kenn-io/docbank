import assert from "node:assert/strict";
import test from "node:test";

import { assertUploadBoundary } from "./check-upload-inputs.mjs";


const required = [
  "vercel.json",
  "website/index.html",
  "docs/zensical.toml",
  "docs/uv.lock",
  "scripts/vercel-install-docs.sh",
  "scripts/vercel-build-docs.sh",
  "scripts/sync-docs-assets.sh",
  "scripts/docs-assets.txt",
  "scripts/docs/build.mjs",
  "scripts/docs/verify-site.mjs",
  "scripts/install.sh",
  "scripts/install.ps1",
].map((filePath) => ({ path: filePath, size: 10 }));


test("accepts the complete static documentation build input", () => {
  assert.doesNotThrow(() => assertUploadBoundary(required));
});


test("rejects a missing build input", () => {
  assert.throws(
    () => assertUploadBoundary(required.filter((file) => file.path !== "vercel.json")),
    /missing required upload: vercel\.json/,
  );
});


for (const forbidden of [
  "payload-1gb.bin",
  "go.mod",
  "deploy/private-data",
  "cmd/docbank/main.go",
  "internal/store/store.go",
  "frontend/package.json",
  ".superpowers/plan.md",
  "docs/superpowers/specs/plan.md",
  ".git/config",
  ".env.local",
  "docs/.env",
  "AGENTS.md",
  "docs/README.md",
  "website/og.svg",
]) {
  test(`rejects forbidden upload ${forbidden}`, () => {
    assert.throws(
      () => assertUploadBoundary([...required, { path: forbidden, size: 10 }]),
      /forbidden upload/,
    );
  });
}


test("rejects an oversized upload within an approved source path", () => {
  const files = [...required, { path: "docs/architecture/oversized.md", size: 10 * 1024 * 1024 }];
  assert.throws(() => assertUploadBoundary(files), /upload exceeds 10 MiB limit/);
});
