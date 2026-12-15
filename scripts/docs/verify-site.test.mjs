import assert from "node:assert/strict";
import { mkdtemp, mkdir, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import path from "node:path";
import test from "node:test";

import { verifySite } from "./verify-site.mjs";


async function write(root, relative, contents) {
  const destination = path.join(root, relative);
  await mkdir(path.dirname(destination), { recursive: true });
  await writeFile(destination, contents);
}


function page({ canonical, body = "", extraHead = "" }) {
  return `<!doctype html>
<html lang="en"><head>
<title>Fixture page</title>
<meta name="description" content="Fixture description.">
<link rel="canonical" href="${canonical}">
<meta property="og:type" content="website">
<meta property="og:title" content="Fixture page">
<meta property="og:description" content="Fixture description.">
<meta property="og:url" content="${canonical}">
<meta property="og:site_name" content="Docbank">
<meta property="og:image" content="https://docbank.ai/og.png">
<meta property="og:image:width" content="1200">
<meta property="og:image:height" content="630">
<meta property="og:image:alt" content="Docbank — Agent-native document system of record">
<meta property="og:image" content="https://docbank.ai/og-square.png">
<meta property="og:image:width" content="1200">
<meta property="og:image:height" content="1200">
<meta property="og:image:alt" content="Docbank — Agent-native document system of record">
<meta name="twitter:card" content="summary_large_image">
<meta name="twitter:title" content="Fixture page">
<meta name="twitter:description" content="Fixture description.">
<meta name="twitter:image" content="https://docbank.ai/og.png">
${extraHead}</head><body><main><h1>Fixture page</h1>${body}</main></body></html>`;
}


async function fixture(t) {
  const root = await mkdtemp(path.join(tmpdir(), "docbank-site-verify-"));
  t.after(() => rm(root, { recursive: true, force: true }));
  const site = path.join(root, "site");
  const website = path.join(root, "website");
  const docs = path.join(root, "docs");
  await write(
    site,
    "index.html",
    page({
      canonical: "https://docbank.ai/",
      body: '<a href="/guide/">Guide</a><img src="/assets/generated/capture.png" alt="Synthetic capture">',
    }),
  );
  await write(
    site,
    "guide/index.html",
    page({ canonical: "https://docbank.ai/guide/", body: '<a href="/docs/">Docs</a>' }),
  );
  await write(
    site,
    "docs/index.html",
    page({ canonical: "https://docbank.ai/docs/", body: '<a href="setup/">Setup</a>' }),
  );
  await write(
    site,
    "docs/setup/index.html",
    page({ canonical: "https://docbank.ai/docs/setup/", body: '<a href="../">Overview</a>' }),
  );
  const markdown = {
    "index.md": "# Product\n",
    "guide.md": "# Guide\n",
    "docs/index.md": "# Operating docs\n",
    "docs/setup.md": "# Setup\n",
  };
  for (const [relative, contents] of Object.entries(markdown)) {
    await write(site, relative, contents);
  }
  await write(website, "index.md", markdown["index.md"]);
  await write(website, "guide.md", markdown["guide.md"]);
  await write(docs, "index.md", markdown["docs/index.md"]);
  await write(docs, "setup.md", markdown["docs/setup.md"]);
  await write(site, "assets/generated/capture.png", "png fixture");
  await write(site, "og.png", "og png fixture");
  await write(site, "og-square.png", "square png fixture");
  await write(
    site,
    "llms.txt",
    [
      "# Docbank",
      "- [Product](https://docbank.ai/index.md)",
      "- [Guide](https://docbank.ai/guide.md)",
      "- [Docs](https://docbank.ai/docs/index.md)",
      "- [Setup](https://docbank.ai/docs/setup.md)",
      "",
    ].join("\n"),
  );
  return {
    site,
    sources: {
      website,
      docs,
      assets: ["capture.png"],
    },
  };
}


test("accepts complete routes, Markdown peers, links, and assets", async (t) => {
  const input = await fixture(t);
  await verifySite(input);
});


for (const [name, html, markdown, error] of [
  ["missing example", "<p><code>docbank next</code></p>", "# Guide\n", /guide\/index\.html: example.*missing from guide\.md/],
  ["partial example", "<p><code>docbank search --j</code></p>", "`docbank search --json`\n", /example.*missing from guide\.md/],
  ["wrapped code span", "<p><code>docbank document list</code></p>", "`docbank document\nlist`\n", null],
  ["multi-backtick code span", "<p><code>docbank search `title`</code></p>", "``docbank search `title` ``\n", null],
  ["example in HTML comment", "<p><code>docbank tag</code></p>", "<!-- `docbank tag` -->\n", /example.*missing from guide\.md/],
  ["product name in code", "<p>Use the <code>Docbank API</code>.</p>", "Use the API.\n", null],
  ["command name within prose", "<p><code>the docbank command</code></p>", "The command.\n", null],
  ["env-prefixed HTML-only", "<p><code>DOCBANK_HOME=/tmp/example docbank future-command</code></p>", "# Guide\n", /example.*missing from guide\.md/],
  ["bare command", "<p><code>docbank</code></p>", "# Guide\n", /example.*missing from guide\.md/],
  ["uppercase Windows executable", "<p><code>DOCBANK.EXE future</code></p>", "# Guide\n", /example.*missing from guide\.md/],
  ["command after comment", "<pre><code># install\ndocbank bogus</code></pre>", "# Guide\n", /example.*missing from guide\.md/],
  ["shell prompt", "<pre><code>$ docbank bogus</code></pre>", "# Guide\n", /example.*missing from guide\.md/],
  ["copy command differs", '<div data-install-command data-command="docbank processing future"><code>docbank tag</code></div>', "`docbank tag`\n", /data-command/],
  ["note does not cover the next example", "<p>Not in the latest release yet</p><p><code>docbank first</code><code>docbank second</code></p>", "Not in the latest release yet\n\n`docbank first`\n\nNot in the latest release yet\n\n`docbank second`\n", /unreleased note only in guide\.md/],
  ["second example without a note", "<p>Not in the latest release yet</p><p><code>docbank first</code><code>docbank second</code></p>", "Not in the latest release yet\n\n`docbank first`\n\n`docbank second`\n", null],
  ["blank lines in fenced example", "<pre><code>docbank first\n\ndocbank second</code></pre>", "```sh\ndocbank first\n\ndocbank second\n```\n", null],
  ["note only in Markdown", "<p><code>docbank next</code></p>", "Not in the latest release yet\n\n`docbank next`\n", /unreleased note only in guide\.md/],
  ["note only in HTML", "<p>Not in the latest release yet</p><p><code>docbank next</code></p>", "`docbank next`\n", /unreleased note only in guide\/index\.html/],
  ["notes in example paragraph", "<p>Not in the latest release yet: <code>docbank next</code></p>", "Not in the latest release yet: `docbank next`\n", null],
  ["notes in list item", "<ul><li>Not in the latest release yet: <code>docbank next</code></li></ul>", "- Not in the latest release yet: `docbank next`\n", null],
  ["note before list", "<p>Not in the latest release yet: <code>docbank next</code></p>", "Not in the latest release yet\n\n- `docbank next`\n", /put the unreleased note directly above an example/],
  ["orphan note", "<p>Not in the latest release yet</p><p>Other text</p>", "# Guide\n", /put the unreleased note directly above an example/],
  ["HTML note with trailing text", "<p>Not in the latest release yet: soon</p><p><code>docbank next</code></p>", "`docbank next`\n", /put the unreleased note directly above an example/],
  ["Markdown orphan note", "<p>Other text</p>", "Not in the latest release yet\n\nOther text\n", /put the unreleased note directly above an example/],
  ["note with prose only", "<p><code>docbank next</code></p>", "Not in the latest release yet: coming soon\n\n`docbank next`\n", /put the unreleased note directly above an example/],
  ["entities and pre", "<pre><code>docbank a &#38;&#x26; docbank b &amp; c</code></pre>", "```sh\ndocbank a && docbank b & c\n```\n", null],
]) {
  test(`website examples: ${name}`, async (t) => {
    const input = await fixture(t);
    await write(input.site, "guide/index.html", page({ canonical: "https://docbank.ai/guide/", body: html }));
    await write(input.site, "guide.md", markdown);
    await write(input.sources.website, "guide.md", markdown);
    if (error) await assert.rejects(() => verifySite(input), error);
    else await verifySite(input);
  });
}


test("accepts the generated 404 page without a canonical peer", async (t) => {
  const input = await fixture(t);
  const notFound = page({
    canonical: "https://docbank.ai/docs/",
    body: '<a href="#__skip">Skip</a>',
  }).replace('<link rel="canonical" href="https://docbank.ai/docs/">', "");
  await write(input.site, "docs/404.html", notFound);

  await verifySite(input);
});


test("rejects a substantive HTML file that is not a directory route", async (t) => {
  const input = await fixture(t);
  await write(
    input.site,
    "docs/orphan.html",
    page({ canonical: "https://docbank.ai/docs/orphan.html" }),
  );

  await assert.rejects(
    () => verifySite(input),
    /docs\/orphan\.html: unsupported substantive HTML route/,
  );
});


test("rejects an HTML route without its Markdown peer", async (t) => {
  const input = await fixture(t);
  await rm(path.join(input.site, "guide.md"));
  await assert.rejects(() => verifySite(input), /guide\/index\.html: missing Markdown peer guide\.md/);
});


test("rejects a stale llms index", async (t) => {
  const input = await fixture(t);
  await write(
    input.site,
    "llms.txt",
    "- [Product](https://docbank.ai/index.md)\n- [Guide](https://docbank.ai/guide.md)\n- [Docs](https://docbank.ai/docs/index.md)\n",
  );
  await assert.rejects(() => verifySite(input), /llms\.txt: missing \/docs\/setup\.md/);
});


test("rejects a broken local link", async (t) => {
  const input = await fixture(t);
  await write(
    input.site,
    "index.html",
    page({ canonical: "https://docbank.ai/", body: '<a href="/missing/">Missing</a>' }),
  );
  await assert.rejects(() => verifySite(input), /index\.html: broken local URL \/missing\//);
});


test("rejects an image that is not site-relative", async (t) => {
  for (const src of [
    "https://raw.githubusercontent.com/example/capture.png",
    "https://docbank.ai/assets/generated/capture.png",
    "//docbank.ai/assets/generated/capture.png",
  ]) {
    const { site, sources } = await fixture(t);
    await write(
      site,
      "docs/setup/index.html",
      page({
        canonical: "https://docbank.ai/docs/setup/",
        body: `<img src="${src}" alt="Capture">`,
      }),
    );
    await assert.rejects(() => verifySite({ site, sources }), /image must use a site-relative URL/);
  }
});


test("rejects a private publishing path", async (t) => {
  const input = await fixture(t);
  await write(input.site, "internal/plan.md", "private\n");
  await assert.rejects(() => verifySite(input), /publishing boundary leaked internal\/plan\.md/);
});


test("rejects an undeclared generated asset", async (t) => {
  const input = await fixture(t);
  await write(input.site, "assets/generated/extra.png", "extra\n");
  await assert.rejects(() => verifySite(input), /undeclared generated asset: extra\.png/);
});


test("rejects a Markdown peer that differs from source", async (t) => {
  const input = await fixture(t);
  await write(input.site, "docs/setup.md", "changed\n");
  await assert.rejects(() => verifySite(input), /docs\/setup\.md: published Markdown differs from source/);
});


test("rejects remote font hosts", async (t) => {
  const input = await fixture(t);
  await write(
    input.site,
    "index.html",
    page({
      canonical: "https://docbank.ai/",
      extraHead: '<link rel="stylesheet" href="https://fonts.googleapis.com/css2">',
    }),
  );
  await assert.rejects(() => verifySite(input), /index\.html: remote font URL/);
});


test("rejects relative or missing social preview image URLs", async (t) => {
  const relative = await fixture(t);
  await write(
    relative.site,
    "index.html",
    page({ canonical: "https://docbank.ai/" }).replace(
      'content="https://docbank.ai/og.png"',
      'content="/og.png"',
    ),
  );
  await assert.rejects(
    () => verifySite(relative),
    /index\.html: og:image must be an absolute https:\/\/docbank\.ai\/ URL/,
  );

  const missing = await fixture(t);
  await rm(path.join(missing.site, "og.png"));
  await assert.rejects(
    () => verifySite(missing),
    /index\.html: broken og:image URL https:\/\/docbank\.ai\/og\.png/,
  );
});


test("checks the square preview file and keeps Twitter on the wide image", async (t) => {
  const input = await fixture(t);
  const html = page({ canonical: "https://docbank.ai/" });
  await write(input.site, "index.html", html.replace(
    'name="twitter:image" content="https://docbank.ai/og.png"',
    'name="twitter:image" content="https://docbank.ai/og-square.png"',
  ));
  await assert.rejects(() => verifySite(input), /Twitter must use the wide Open Graph image/);

  await write(input.site, "index.html", html.replace('content="630"', 'content="1200"'));
  await assert.rejects(() => verifySite(input), /expected 1200×630 and 1200×1200/);

  await write(input.site, "index.html", html);
  await rm(path.join(input.site, "og-square.png"));
  await assert.rejects(() => verifySite(input), /broken og:image URL https:\/\/docbank\.ai\/og-square\.png/);
});
