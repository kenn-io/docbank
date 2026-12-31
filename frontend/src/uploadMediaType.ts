const pdfMarker = "%PDF-";
const mediaTypePattern = /^[a-z0-9!#$&^_.+-]+\/[a-z0-9!#$&^_.+-]+$/;
const utf8Decoder = new TextDecoder("utf-8", { fatal: true });
const webArchiveExtensions = new Set([".mhtml", ".mht", ".doc"]);

// This is an upload hint. The daemon verifies the complete MIME tree before
// extracting a page. Addressed messages stay on the mail path.
function looksLikeWebArchive(head: Uint8Array): boolean {
  const prefix = new TextDecoder("latin1").decode(head);
  const end = prefix.search(/\r?\n\r?\n/);
  if (end < 0) return false;
  const headers = prefix.slice(0, end).replace(/\r?\n[ \t]+/g, " ");
  if (/^(?:to|cc|bcc|return-path|received|delivered-to|sender):|^from:.*@/im.test(headers)) {
    return false;
  }
  const type = /^content-type:[ \t]*multipart\/related[ \t]*;(.*)$/im.exec(headers)?.[1];
  if (!type) return false;
  const match = /(?:^|;)[ \t]*boundary=(?:"([^"]+)"|([^;\s]+))/i.exec(type);
  const boundary = match?.[1] ?? match?.[2];
  return (
    !!boundary &&
    boundary.length <= 70 &&
    prefix
      .slice(end)
      .split("\n")
      .some((line) => line.trimEnd() === "--" + boundary)
  );
}

const textExtensions: Readonly<Record<string, string>> = {
  ".css": "text/css",
  ".csv": "text/csv",
  ".go": "text/x-go",
  ".htm": "text/html",
  ".html": "text/html",
  ".ics": "text/calendar",
  ".js": "text/javascript",
  ".cjs": "text/javascript",
  ".mjs": "text/javascript",
  ".json": "application/json",
  ".jsonl": "application/x-ndjson",
  ".latex": "application/x-tex",
  ".log": "text/plain",
  ".markdown": "text/markdown",
  ".md": "text/markdown",
  ".ndjson": "application/x-ndjson",
  ".py": "text/x-python",
  ".rst": "text/x-rst",
  ".sh": "text/x-shellscript",
  ".svg": "image/svg+xml",
  ".tex": "application/x-tex",
  ".text": "text/plain",
  ".tsv": "text/tab-separated-values",
  ".txt": "text/plain",
  ".vcf": "text/vcard",
  ".xhtml": "application/xhtml+xml",
  ".xml": "application/xml",
  ".xmp": "application/rdf+xml",
  ".yaml": "application/yaml",
  ".yml": "application/yaml",
};

const emptyBinaryExtensions: Readonly<Record<string, string>> = {
  ".arw": "image/x-sony-arw",
  ".avi": "video/x-msvideo",
  ".avif": "image/avif",
  ".cr2": "image/x-canon-cr2",
  ".dng": "image/x-adobe-dng",
  ".doc": "application/msword",
  ".docx": "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
  ".epub": "application/epub+zip",
  ".flac": "audio/flac",
  ".gif": "image/gif",
  ".gz": "application/gzip",
  ".heic": "image/heic",
  ".jpeg": "image/jpeg",
  ".jpg": "image/jpeg",
  ".m4a": "audio/mp4",
  ".mka": "audio/x-matroska",
  ".mkv": "video/x-matroska",
  ".mov": "video/quicktime",
  ".mp3": "audio/mpeg",
  ".mp4": "video/mp4",
  ".nef": "image/x-nikon-nef",
  ".odp": "application/vnd.oasis.opendocument.presentation",
  ".ods": "application/vnd.oasis.opendocument.spreadsheet",
  ".odt": "application/vnd.oasis.opendocument.text",
  ".oga": "audio/ogg",
  ".ogg": "audio/ogg",
  ".ogv": "video/ogg",
  ".opus": "audio/ogg",
  ".pdf": "application/pdf",
  ".png": "image/png",
  ".ppt": "application/vnd.ms-powerpoint",
  ".pptx": "application/vnd.openxmlformats-officedocument.presentationml.presentation",
  ".raf": "image/x-fuji-raf",
  ".rtf": "application/rtf",
  ".tif": "image/tiff",
  ".tiff": "image/tiff",
  ".wav": "audio/wav",
  ".weba": "audio/webm",
  ".webm": "video/webm",
  ".webp": "image/webp",
  ".xls": "application/vnd.ms-excel",
  ".xlsx": "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
  ".zip": "application/zip",
};

const zipExtensions: Readonly<Record<string, string>> = {
  ".docx": "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
  ".epub": "application/epub+zip",
  ".odp": "application/vnd.oasis.opendocument.presentation",
  ".ods": "application/vnd.oasis.opendocument.spreadsheet",
  ".odt": "application/vnd.oasis.opendocument.text",
  ".pptx": "application/vnd.openxmlformats-officedocument.presentationml.presentation",
  ".xlsx": "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
};

const oleExtensions: Readonly<Record<string, string>> = {
  ".doc": "application/msword",
  ".ppt": "application/vnd.ms-powerpoint",
  ".xls": "application/vnd.ms-excel",
};

const tiffRawExtensions: Readonly<Record<string, string>> = {
  ".arw": "image/x-sony-arw",
  ".cr2": "image/x-canon-cr2",
  ".dng": "image/x-adobe-dng",
  ".nef": "image/x-nikon-nef",
};

const textApplicationMediaTypes = new Set([
  "application/json",
  "application/jsonl",
  "application/rdf+xml",
  "application/x-ndjson",
  "application/x-tex",
  "application/xml",
  "application/yaml",
  "image/svg+xml",
]);

function abortError(): DOMException {
  return new DOMException("The operation was aborted.", "AbortError");
}

function fileExtension(filename: string): string {
  const slash = Math.max(filename.lastIndexOf("/"), filename.lastIndexOf("\\"));
  const base = slash >= 0 ? filename.slice(slash + 1) : filename;
  const dot = base.lastIndexOf(".");
  return dot >= 0 ? base.slice(dot).toLowerCase() : "";
}

function normalizeMediaType(value: string): string {
  const base = (value.split(";", 1)[0] ?? "").trim().toLowerCase();
  return mediaTypePattern.test(base) ? base : "";
}

function isTextFamilyMediaType(mediaType: string): boolean {
  return mediaType.startsWith("text/") || textApplicationMediaTypes.has(mediaType);
}

function matchesBytes(bytes: Uint8Array, offset: number, expected: readonly number[]): boolean {
  if (bytes.length < offset + expected.length) return false;
  for (let i = 0; i < expected.length; i++) {
    if (bytes[offset + i] !== expected[i]) return false;
  }
  return true;
}

function matchesASCII(bytes: Uint8Array, offset: number, text: string): boolean {
  if (bytes.length < offset + text.length) return false;
  for (let i = 0; i < text.length; i++) {
    if (bytes[offset + i] !== text.charCodeAt(i)) return false;
  }
  return true;
}

function hasPDFMarker(head: Uint8Array, ext: string): boolean {
  if (matchesASCII(head, 0, pdfMarker)) return true;
  if (ext !== ".pdf") return false;
  return head.some((byte, i) => byte === 0x25 && matchesASCII(head, i, pdfMarker));
}

function sniffBinaryMediaType(head: Uint8Array, ext: string): string {
  if (hasPDFMarker(head, ext)) return "application/pdf";
  if (matchesASCII(head, 0, "{\\rtf")) return "application/rtf";
  if (matchesBytes(head, 0, [0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a])) return "image/png";
  if (matchesBytes(head, 0, [0xff, 0xd8, 0xff])) return "image/jpeg";
  if (matchesASCII(head, 0, "GIF87a") || matchesASCII(head, 0, "GIF89a")) return "image/gif";
  if (matchesASCII(head, 0, "RIFF") && head.length >= 12) {
    if (matchesASCII(head, 8, "WEBP")) return "image/webp";
    if (matchesASCII(head, 8, "WAVE")) return "audio/wav";
    if (matchesASCII(head, 8, "AVI ")) return "video/x-msvideo";
  }
  if (
    matchesBytes(head, 0, [0x49, 0x49, 0x2a, 0x00]) ||
    matchesBytes(head, 0, [0x4d, 0x4d, 0x00, 0x2a])
  ) {
    return tiffRawExtensions[ext] ?? "image/tiff";
  }
  if (
    matchesBytes(head, 0, [0x50, 0x4b, 0x03, 0x04]) ||
    matchesBytes(head, 0, [0x50, 0x4b, 0x05, 0x06]) ||
    matchesBytes(head, 0, [0x50, 0x4b, 0x07, 0x08])
  ) {
    return zipExtensions[ext] ?? "application/zip";
  }
  if (matchesBytes(head, 0, [0x1f, 0x8b])) return "application/gzip";
  if (matchesBytes(head, 0, [0xd0, 0xcf, 0x11, 0xe0, 0xa1, 0xb1, 0x1a, 0xe1])) {
    return oleExtensions[ext] ?? "application/x-ole-storage";
  }
  if (matchesBytes(head, 0, [0x1a, 0x45, 0xdf, 0xa3])) {
    if (ext === ".mka") return "audio/x-matroska";
    if (ext === ".webm") return "video/webm";
    if (ext === ".weba") return "audio/webm";
    return "video/x-matroska";
  }
  if (matchesASCII(head, 0, "OggS") && head.length >= 5 && head[4] === 0) {
    if (ext === ".oga" || ext === ".ogg" || ext === ".opus") return "audio/ogg";
    if (ext === ".ogv") return "video/ogg";
    return "application/ogg";
  }
  if (head.length >= 12 && head[0] === 0 && matchesASCII(head, 4, "ftyp")) {
    const brand = String.fromCharCode(head[8]!, head[9]!, head[10]!, head[11]!);
    if (["heic", "heix", "hevc", "hevx", "mif1", "msf1"].includes(brand)) return "image/heic";
    if (brand === "avif" || brand === "avis") return "image/avif";
    if (brand === "M4A " || brand === "M4B " || ext === ".m4a") return "audio/mp4";
    if (brand === "qt  " || ext === ".mov") return "video/quicktime";
    return "video/mp4";
  }
  if (
    head.length >= 8 &&
    matchesASCII(head, 0, "fLaC") &&
    (head[4]! & 0x7f) === 0 &&
    head[5] === 0 &&
    head[6] === 0 &&
    head[7] === 0x22
  ) {
    return "audio/flac";
  }
  if (
    head.length >= 10 &&
    matchesASCII(head, 0, "ID3") &&
    head[3]! <= 4 &&
    head[4] === 0 &&
    (head[5]! & 0x0f) === 0 &&
    ((head[6]! | head[7]! | head[8]! | head[9]!) & 0x80) === 0
  ) {
    return "audio/mpeg";
  }
  if (
    head.length >= 2 &&
    head[0] === 0xff &&
    (head[1] === 0xfb || head[1] === 0xf3 || head[1] === 0xf2 || head[1] === 0xfa)
  ) {
    return "audio/mpeg";
  }
  return "";
}

function isBinaryControlByte(byte: number): boolean {
  return (
    byte <= 0x08 ||
    byte === 0x0b ||
    (byte >= 0x0e && byte <= 0x1a) ||
    (byte >= 0x1c && byte <= 0x1f) ||
    byte === 0x7f
  );
}

function trimTrailingIncompleteUTF8(bytes: Uint8Array, start: number, end: number): number {
  let i = end - 1;
  let continuations = 0;
  while (i >= start && continuations < 3 && (bytes[i]! & 0xc0) === 0x80) {
    i--;
    continuations++;
  }
  if (i < start) return end;
  const lead = bytes[i]!;
  let expected = 1;
  if (lead >= 0xc2 && lead <= 0xdf) expected = 2;
  else if (lead >= 0xe0 && lead <= 0xef) expected = 3;
  else if (lead >= 0xf0 && lead <= 0xf4) expected = 4;
  else return end;
  return end - i < expected ? i : end;
}

function isUTF8Text(head: Uint8Array, truncated: boolean): boolean {
  let start = 0;
  if (head.length >= 3 && head[0] === 0xef && head[1] === 0xbb && head[2] === 0xbf) {
    start = 3;
  }
  let end = head.length;
  if (truncated) {
    end = trimTrailingIncompleteUTF8(head, start, end);
  }
  if (start >= end) {
    return head.length === 3 && start === 3 && !truncated;
  }
  for (let i = start; i < end; i++) {
    if (isBinaryControlByte(head[i]!)) return false;
  }
  try {
    utf8Decoder.decode(head.subarray(start, end));
    return true;
  } catch {
    return false;
  }
}

/**
 * Resolves a file's upload media type from its leading bytes, filename, and
 * browser-supplied type. Prefers byte sniffing over extensions and browser
 * guesses so misnamed binaries stay binary while text files without browser
 * MIME mappings (such as Markdown, YAML, JSONL, TeX, and extensionless text)
 * receive searchable text media types.
 */
export function detectMediaType(
  filename: string,
  head: Uint8Array,
  browserType = "",
  truncated = false,
): string {
  const ext = fileExtension(filename);
  if (ext === ".eml") return "message/rfc822";

  const normalizedBrowser = normalizeMediaType(browserType);
  if (head.length === 0) {
    if (ext === ".raf") return "image/x-fuji-raf";
    const fromExtension = textExtensions[ext] ?? emptyBinaryExtensions[ext];
    if (fromExtension) return fromExtension;
    if (normalizedBrowser && normalizedBrowser !== "application/octet-stream") {
      return normalizedBrowser;
    }
    return "application/octet-stream";
  }

  const binary = sniffBinaryMediaType(head, ext);
  if (binary) return binary;

  if (webArchiveExtensions.has(ext) && looksLikeWebArchive(head)) {
    // Match file imports so local-text can still search text archives.
    return ext === ".doc" || head.includes(0) ? "multipart/related" : "text/plain";
  }

  const refined = textExtensions[ext];
  if (refined) {
    const utf16 = (head[0] === 0xff && head[1] === 0xfe) || (head[0] === 0xfe && head[1] === 0xff);
    if (utf16 || !head.some(isBinaryControlByte)) return refined;
  }

  if (isUTF8Text(head, truncated)) {
    if (normalizedBrowser && isTextFamilyMediaType(normalizedBrowser)) {
      return normalizedBrowser;
    }
    return "text/plain";
  }

  if (ext === ".raf") return "image/x-fuji-raf";
  if (normalizedBrowser && !isTextFamilyMediaType(normalizedBrowser)) {
    return normalizedBrowser;
  }
  return "application/octet-stream";
}

export async function detectUploadMediaType(file: File, signal?: AbortSignal): Promise<string> {
  if (signal?.aborted) throw abortError();
  const ext = fileExtension(file.name);
  const length = Math.min(
    file.size,
    webArchiveExtensions.has(ext) ? 64 * 1024 : ext === ".pdf" ? 1024 : 512,
  );
  const head =
    length > 0 ? new Uint8Array(await file.slice(0, length).arrayBuffer()) : new Uint8Array(0);
  if (signal?.aborted) throw abortError();
  return detectMediaType(file.name, head, file.type, file.size > head.length);
}
