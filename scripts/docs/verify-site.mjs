import { lstat, readFile, readdir } from "node:fs/promises";
import path from "node:path";


export const canonicalOrigin = "https://docbank.ai";
const forbiddenParts = new Set([
  ".git",
  ".superpowers",
  "internal",
  "overrides",
  "reports",
  "superpowers",
]);
const requiredMetadata = [
  "description",
  "og:type",
  "og:title",
  "og:description",
  "og:url",
  "og:site_name",
  "twitter:card",
  "twitter:title",
  "twitter:description",
  "twitter:image",
];


async function filesUnder(root) {
  const files = [];
  async function visit(directory, prefix = "") {
    for (const entry of await readdir(directory, { withFileTypes: true })) {
      const relative = prefix ? `${prefix}/${entry.name}` : entry.name;
      const absolute = path.join(directory, entry.name);
      const metadata = await lstat(absolute);
      if (metadata.isSymbolicLink()) {
        throw new Error(`publishing boundary contains symlink: ${relative}`);
      }
      if (metadata.isDirectory()) await visit(absolute, relative);
      else if (metadata.isFile()) files.push(relative);
    }
  }
  await visit(root);
  return files.sort();
}


function attributes(raw) {
  const result = new Map();
  const expression = /([A-Za-z_:][A-Za-z0-9_.:-]*)\s*=\s*(?:"([^"]*)"|'([^']*)')/g;
  for (const match of raw.matchAll(expression)) {
    result.set(match[1].toLowerCase(), match[2] ?? match[3] ?? "");
  }
  return result;
}


function parsePage(contents) {
  const metadata = new Map();
  const previews = [];
  const urls = [];
  const images = [];
  const anchors = new Set();
  let canonical = "";
  for (const match of contents.matchAll(/<([A-Za-z0-9]+)\b([^>]*)>/g)) {
    const tag = match[1].toLowerCase();
    const attrs = attributes(match[2]);
    if (attrs.get("id")) anchors.add(attrs.get("id"));
    if (tag === "a" && attrs.get("name")) anchors.add(attrs.get("name"));
    if (tag === "link" && attrs.get("rel") === "canonical") {
      canonical = attrs.get("href") ?? "";
    }
    if (tag === "meta" && attrs.get("content")) {
      const key = attrs.get("property") ?? attrs.get("name");
      if (key === "og:image") {
        previews.push({ url: attrs.get("content") });
      } else if (previews.length && ["og:image:width", "og:image:height", "og:image:alt"].includes(key)) {
        previews.at(-1)[key.slice("og:image:".length)] = attrs.get("content");
      } else if (key) {
        metadata.set(key, attrs.get("content"));
      }
    }
    for (const key of ["href", "src"]) {
      if (attrs.get(key)) urls.push(attrs.get(key));
    }
    if (tag === "img" && attrs.get("src")) images.push(attrs.get("src"));
  }
  return {
    anchors,
    canonical,
    images,
    metadata,
    previews,
    title: /<title(?:\s[^>]*)?>\s*[^<\s][^<]*<\/title>/i.test(contents),
    urls,
  };
}


function routeForHtml(relative) {
  if (relative === "index.html") return "/";
  return `/${relative.replace(/index\.html$/, "")}`;
}


function markdownPeer(relative) {
  if (relative === "index.html") return "index.md";
  if (relative === "guide/index.html") return "guide.md";
  if (relative === "docs/index.html") return "docs/index.md";
  if (!relative.endsWith("/index.html")) return null;
  return relative.replace(/\/index\.html$/, ".md");
}


function htmlForMarkdown(relative) {
  if (relative === "index.md") return "index.html";
  if (relative === "guide.md") return "guide/index.html";
  if (relative === "docs/index.md") return "docs/index.html";
  return relative.replace(/\.md$/, "/index.html");
}


function targetForUrl(site, page, raw) {
  if (/^(?:mailto|tel|data|javascript):/i.test(raw)) return null;
  const base = `${canonicalOrigin}${routeForHtml(page)}`;
  let resolved;
  try {
    resolved = new URL(raw, base);
  } catch {
    return { error: "invalid" };
  }
  if (resolved.origin !== canonicalOrigin) return null;
  let relative = decodeURIComponent(resolved.pathname).replace(/^\//, "");
  if (relative === "" || relative.endsWith("/")) relative += "index.html";
  else if (path.posix.extname(relative) === "") relative += "/index.html";
  return {
    absolute: path.join(site, ...relative.split("/")),
    fragment: decodeURIComponent(resolved.hash.replace(/^#/, "")),
    relative,
  };
}


async function compareSource(site, relative, source, errors) {
  try {
    const [published, original] = await Promise.all([
      readFile(path.join(site, ...relative.split("/"))),
      readFile(source),
    ]);
    if (!published.equals(original)) {
      errors.push(`${relative}: published Markdown differs from source`);
    }
  } catch (error) {
    if (error?.code === "ENOENT") {
      errors.push(`${relative}: Markdown source is missing`);
      return;
    }
    throw error;
  }
}


const unreleasedNote = "Not in the latest release yet";
const entities = { amp: "&", lt: "<", gt: ">", quot: '"', apos: "'", nbsp: " " };


function plainText(html) {
  return html
    .replace(/<[^>]*>/g, "")
    .replace(/&(?:#(\d+)|#x([\da-f]+)|(\w+));/gi, (match, decimal, hex, name) =>
      decimal || hex ? String.fromCodePoint(decimal ? Number(decimal) : parseInt(hex, 16)) : entities[name] ?? match)
    .replace(/\s+/g, " ")
    .trim();
}


// The release check reads only the Markdown copy, so each HTML example must
// appear there, under the unreleased note in both copies or in neither.
function compareWebsiteExamples(html, markdown, htmlName, markdownName, errors) {
  const noted = (own, previous) => own.replace(/^(?:[-*+]|\d+[.)])\s+/, "").startsWith(unreleasedNote) || previous === unreleasedNote;
  const normalize = (value) => value.replace(/\s+/g, " ").trim();
  const visibleMarkdown = markdown.replace(/<!--[\s\S]*?-->/g, (comment) => comment.replace(/[^\n]/g, ""));
  const protectedFences = visibleMarkdown.replace(/^ {0,3}(`{3,}|~{3,})[^\n]*\n[\s\S]*?^ {0,3}\1[ \t]*(?=\r?$)/gm, (fence) => fence.replace(/\n(?=\s*\n)/g, "\v"));
  const rawBlocks = protectedFences.split(/\n\s*\n/).map((block) => block.replace(/\v/g, "\n"));
  const blocks = rawBlocks.map(normalize);
  const examples = rawBlocks.map((block) => [...block.matchAll(/^ {0,3}(`{3,}|~{3,})[^\n]*\n([\s\S]*?)\n {0,3}\1|(?<!`)(`+)(?!`)([\s\S]*?)(?<!`)\3(?!`)/gm)].map((match) => normalize(match[2] ?? match[4])));
  for (const match of html.matchAll(/<(code|pre)\b[^>]*>([\s\S]*?)<\/\1>/gi)) {
    const example = plainText(match[2]);
    if (!match[2].split("\n").some((line) => /^(?:\$\s*)?(?:[A-Za-z_]\w*=\S*\s+)*docbank(?:\s|$)/.test(plainText(line)) || /^(?:\$\s*)?(?:[A-Za-z_]\w*=\S*\s+)*docbank\.exe(?:\s|$)/i.test(plainText(line)))) continue;
    const before = html.slice(0, match.index).split(/<\/?(?:p|li)\b[^>]*>/i);
    const own = before.pop();
    const previous = /<\/(?:code|pre)\s*>/i.test(own) ? "" : before.map(plainText).filter(Boolean).at(-1);
    const htmlNoted = noted(plainText(own), previous);
    const candidates = examples.flatMap((entries, i) => entries.includes(example) ? [i] : []);
    if (candidates.length === 0) {
      errors.push(`${htmlName}: example ${JSON.stringify(example)} is missing from ${markdownName}`);
    } else if (!candidates.some((i) => noted(blocks[i], blocks[i - 1]) === htmlNoted)) {
      errors.push(`${htmlName} and ${markdownName}: ${JSON.stringify(example)} has an unreleased note only in ${htmlNoted ? htmlName : markdownName}`);
    }
  }
  for (const match of html.matchAll(/<([a-z][\w-]*)\b([^>]*)>\s*<code\b[^>]*>([\s\S]*?)<\/code>/gi)) {
    const command = attributes(match[2]).get("data-command");
    if (command !== undefined && plainText(command) !== plainText(match[3])) {
      errors.push(`${htmlName}: data-command differs from the displayed example`);
    }
  }
  const exampleTag = /<(?:code|pre)\b/i;
  for (const match of html.matchAll(/<p\b[^>]*>([\s\S]*?)<\/p>/gi)) {
    const value = plainText(match[1]);
    if (!value.startsWith(unreleasedNote) || exampleTag.test(match[1])) continue;
    const next = html.slice(match.index + match[0].length).match(/^\s*<(p|pre)\b[^>]*>([\s\S]*?)<\/\1>/i);
    if (value !== unreleasedNote || !next || (next[1].toLowerCase() !== "pre" && !exampleTag.test(next[2]))) {
      errors.push(`${htmlName}: put the unreleased note directly above an example`);
    }
  }
  if (blocks.some((block, i) => block.startsWith(unreleasedNote) && !block.includes("`") && (block !== unreleasedNote || /^(?:[-*+]\s|\d+[.)]\s|\|)/.test(blocks[i + 1] ?? "") || !/`[^`]+`|^```|^~~~/.test(blocks[i + 1] ?? "")))) {
    errors.push(`${markdownName}: put the unreleased note directly above an example`);
  }
}


export async function verifySite({ site, sources }) {
  const errors = [];
  const files = await filesUnder(site);
  const fileSet = new Set(files);
  for (const relative of files) {
    const parts = relative.split("/");
    if (parts.some((part) => forbiddenParts.has(part))) {
      errors.push(`publishing boundary leaked ${relative}`);
    }
  }

  const htmlFiles = files.filter((relative) => relative.endsWith(".html"));
  if (htmlFiles.length === 0) errors.push("no HTML pages were built");
  const parsedPages = new Map();
  for (const relative of htmlFiles) {
    const contents = await readFile(path.join(site, ...relative.split("/")), "utf8");
    const parsed = parsePage(contents);
    parsedPages.set(relative, parsed);
    if (!parsed.title) errors.push(`${relative}: missing title`);
    for (const key of requiredMetadata) {
      if (!parsed.metadata.get(key)) errors.push(`${relative}: missing ${key} metadata`);
    }
    if (!relative.endsWith("404.html")) {
      const expectedCanonical = `${canonicalOrigin}${routeForHtml(relative)}`;
      if (parsed.canonical !== expectedCanonical) {
        errors.push(`${relative}: canonical is ${parsed.canonical || "missing"}; expected ${expectedCanonical}`);
      }
      if (parsed.metadata.get("og:url") !== expectedCanonical) {
        errors.push(`${relative}: og:url does not match its route`);
      }
    }
    const [wide, square] = parsed.previews;
    if (parsed.previews.length !== 2 || wide.url === square.url ||
        wide.height !== "630" || square.height !== "1200" ||
        parsed.previews.some((image) => image.width !== "1200" || !image.alt)) {
      errors.push(`${relative}: expected 1200×630 and 1200×1200 Open Graph images in that order with alt text`);
    }
    if (parsed.metadata.get("twitter:card") !== "summary_large_image" ||
        parsed.metadata.get("twitter:image") !== wide?.url) {
      errors.push(`${relative}: Twitter must use the wide Open Graph image with summary_large_image`);
    }
    for (const { url: imageUrl } of parsed.previews) {
      if (!imageUrl.startsWith(`${canonicalOrigin}/`)) {
        errors.push(`${relative}: og:image must be an absolute ${canonicalOrigin}/ URL: ${imageUrl}`);
        continue;
      }
      const target = targetForUrl(site, relative, imageUrl);
      if (!target || target.error || !fileSet.has(target.relative)) {
        errors.push(`${relative}: broken og:image URL ${imageUrl}`);
      }
    }
    if (/fonts\.(?:googleapis|gstatic)\.com/i.test(contents)) {
      errors.push(`${relative}: remote font URL`);
    }
  }

  for (const relative of htmlFiles) {
    const parsed = parsedPages.get(relative);
    for (const raw of parsed.images) {
      if (/^[a-z][a-z0-9+.-]*:|^\/\//i.test(raw)) {
        errors.push(`${relative}: image must use a site-relative URL: ${raw}`);
      }
    }
    for (const raw of parsed.urls) {
      const target = targetForUrl(site, relative, raw);
      if (target === null) continue;
      if (target.error || !fileSet.has(target.relative)) {
        errors.push(`${relative}: broken local URL ${raw}`);
        continue;
      }
      if (
        target.fragment &&
        target.fragment !== "__skip" &&
        target.relative.endsWith(".html")
      ) {
        const destination = parsedPages.get(target.relative);
        if (destination && !destination.anchors.has(target.fragment)) {
          errors.push(`${relative}: broken local fragment ${raw}`);
        }
      }
    }
  }

  const markdownFiles = files.filter((relative) => relative.endsWith(".md"));
  for (const relative of htmlFiles) {
    if (relative.endsWith("404.html")) continue;
    const peer = markdownPeer(relative);
    if (peer === null) {
      errors.push(`${relative}: unsupported substantive HTML route`);
      continue;
    }
    if (!fileSet.has(peer)) errors.push(`${relative}: missing Markdown peer ${peer}`);
  }
  for (const relative of markdownFiles) {
    const rendered = htmlForMarkdown(relative);
    if (!fileSet.has(rendered)) errors.push(`${relative}: missing HTML route ${rendered}`);
    if (relative === "index.md" || relative === "guide.md") {
      await compareSource(site, relative, path.join(sources.website, relative), errors);
      if (fileSet.has(rendered)) {
        const read = (name) => readFile(path.join(site, ...name.split("/")), "utf8");
        compareWebsiteExamples(await read(rendered), await read(relative), rendered, relative, errors);
      }
    } else if (relative.startsWith("docs/")) {
      const sourceRelative = relative.slice("docs/".length);
      await compareSource(site, relative, path.join(sources.docs, sourceRelative), errors);
    }
  }

  if (!fileSet.has("llms.txt")) {
    errors.push("llms.txt: missing from site root");
  } else {
    const llms = await readFile(path.join(site, "llms.txt"), "utf8");
    const indexed = new Set(
      [...llms.matchAll(/https:\/\/docbank\.ai(\/[^)\s]+\.md)/g)].map(
        (match) => match[1],
      ),
    );
    for (const relative of markdownFiles) {
      const route = `/${relative}`;
      if (!indexed.has(route)) errors.push(`llms.txt: missing ${route}`);
    }
    for (const route of indexed) {
      if (!fileSet.has(route.slice(1))) errors.push(`llms.txt: missing page ${route}`);
    }
  }

  const generatedPrefix = "assets/generated/";
  const generated = files
    .filter((relative) => relative.startsWith(generatedPrefix))
    .map((relative) => relative.slice(generatedPrefix.length));
  const declared = [...sources.assets].sort();
  for (const name of generated) {
    if (!declared.includes(name)) errors.push(`undeclared generated asset: ${name}`);
  }
  for (const name of declared) {
    if (!generated.includes(name)) errors.push(`missing generated asset: ${name}`);
  }

  for (const relative of files.filter((name) => name.endsWith(".css"))) {
    const contents = await readFile(path.join(site, ...relative.split("/")), "utf8");
    if (/fonts\.(?:googleapis|gstatic)\.com/i.test(contents)) {
      errors.push(`${relative}: remote font URL`);
    }
  }

  if (errors.length > 0) {
    throw new Error(`built site validation failed:\n  ${errors.join("\n  ")}`);
  }
  return { htmlPages: htmlFiles.length, markdownPages: markdownFiles.length };
}
