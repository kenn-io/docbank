import { lstat, readFile, readdir } from "node:fs/promises";
import { createRequire } from "node:module";
import path from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";

const require = createRequire(new URL("../../frontend/package.json", import.meta.url));
const ignore = require("ignore");

const requiredUploads = [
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
];

const maximumUploadBytes = 10 * 1024 * 1024;

const allowedUploads = new Set([
  ...requiredUploads,
  "LICENSES/Inter-OFL-1.1.txt",
  "LICENSES/JetBrains-Mono-OFL-1.1.txt",
  "docs/llms.txt",
  "docs/overrides/main.html",
  "docs/pyproject.toml",
  "docs/scripts/check_built_site.py",
  "docs/scripts/check_markdown_sources.py",
  "docs/stylesheets/extra.css",
  "docs/zensical-docs.sh",
  "website/favicon.svg",
  "website/og.png",
  "website/og-square.png",
  "website/fonts/Inter-Medium.woff2",
  "website/fonts/Inter-Regular.woff2",
  "website/fonts/Inter-SemiBold.woff2",
  "website/fonts/JetBrainsMono-Bold.woff2",
  "website/fonts/JetBrainsMono-Regular.woff2",
  "website/fonts/JetBrainsMono-SemiBold.woff2",
  "website/guide.md",
  "website/guide/index.html",
  "website/index.html",
  "website/index.md",
  "website/scripts/site.js",
  "website/styles/site.css",
]);

const allowedUploadPatterns = [
  /^docs\/(?!README\.md$)[^/]+\.md$/,
  /^docs\/(?:agents|architecture|usage)\/[^/]+\.md$/,
  /^website\/assets\/[a-z0-9][a-z0-9-]*\.svg$/,
];

function isAllowed(upload) {
  return allowedUploads.has(upload)
    || allowedUploadPatterns.some((pattern) => pattern.test(upload));
}

// Checks the files collectUploadInputs selected against the public allowlist
// and the upload size limit.
export function assertUploadBoundary(files) {
  const uploads = new Set(files.map((file) => file.path));
  for (const required of requiredUploads) {
    if (!uploads.has(required)) throw new Error(`missing required upload: ${required}`);
  }
  for (const upload of uploads) {
    if (!isAllowed(upload)) throw new Error(`forbidden upload: ${upload}`);
  }
  const totalBytes = files.reduce((total, file) => total + file.size, 0);
  if (totalBytes > maximumUploadBytes) {
    throw new Error(`upload exceeds 10 MiB limit: ${totalBytes} bytes`);
  }
  return [...uploads].sort();
}

export async function collectUploadInputs(root) {
  const excluded = ignore().add(await readFile(path.join(root, ".vercelignore"), "utf8"));
  const files = [];
  async function visit(directory) {
    const entries = await readdir(path.join(root, directory), { withFileTypes: true });
    for (const entry of entries) {
      const relative = directory ? `${directory}/${entry.name}` : entry.name;
      if (excluded.ignores(relative + (entry.isDirectory() ? "/" : ""))) continue;
      if (entry.isDirectory()) {
        await visit(relative);
      } else if (entry.isFile()) {
        const { size } = await lstat(path.join(root, relative));
        files.push({ path: relative, size });
      } else {
        throw new Error(`unsupported upload input: ${relative}`);
      }
    }
  }
  await visit("");
  return files.sort((a, b) => a.path.localeCompare(b.path));
}

const invokedPath = process.argv[1] ? pathToFileURL(path.resolve(process.argv[1])).href : "";
if (import.meta.url === invokedPath) {
  try {
    const root = fileURLToPath(new URL("../../", import.meta.url));
    const files = await collectUploadInputs(root);
    const uploads = assertUploadBoundary(files);
    process.stdout.write(`validated ${uploads.length} local documentation upload files\n`);
  } catch (error) {
    process.stderr.write(`${error.message}\n`);
    process.exitCode = 1;
  }
}
