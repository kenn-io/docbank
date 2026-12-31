import { readFileSync } from "node:fs";
import { resolve } from "node:path";
import { describe, expect, it } from "vite-plus/test";
import { detectMediaType, detectUploadMediaType } from "./uploadMediaType.js";

const encode = (text: string): Uint8Array => new TextEncoder().encode(text);

describe("detectMediaType", () => {
  it.each([
    ["notes.txt", "# plain text\n", "", "text/plain"],
    ["notes.md", "# Heading\n\nBody text.\n", "", "text/markdown"],
    ["NOTES.MARKDOWN", "# Heading\n", "", "text/markdown"],
    ["data.json", '{"zebra": true}\n', "", "application/json"],
    ["events.jsonl", '{"seq": 1}\n{"seq": 2}\n', "", "application/x-ndjson"],
    ["events.jsonl", '{"seq": 1}\n{"seq": 2}\n', "application/jsonl", "application/x-ndjson"],
    ["events.ndjson", '{"seq": 1}\n{"seq": 2}\n', "", "application/x-ndjson"],
    ["config.yaml", "name: studio\n", "", "application/yaml"],
    ["config.YML", "name: studio\n", "", "application/yaml"],
    ["paper.tex", "\\documentclass{article}\n", "", "application/x-tex"],
    ["paper.latex", "\\documentclass{article}\n", "", "application/x-tex"],
    ["guide.rst", "Title\n=====\n", "", "text/x-rst"],
    ["main.go", "package main\n", "", "text/x-go"],
    ["report.csv", "a,b\n1,2\n", "", "text/csv"],
    ["report.csv", "a,b\n1,2\n", "application/vnd.ms-excel", "text/csv"],
    ["table.tsv", "a\tb\n1\t2\n", "", "text/tab-separated-values"],
    ["page.html", "<!doctype html><p>hi</p>", "", "text/html"],
    ["page.xhtml", '<html xmlns="http://www.w3.org/1999/xhtml"/>', "", "application/xhtml+xml"],
    ["styles.css", "body { margin: 0; }\n", "", "text/css"],
    ["feed.xml", '<?xml version="1.0"?><root/>', "", "application/xml"],
    ["feed.xml", '<?xml version="1.0"?><root/>', "text/xml", "application/xml"],
    ["sidecar.xmp", '<x:xmpmeta xmlns:x="adobe:ns:meta/"/>', "", "application/rdf+xml"],
    ["diagram.svg", '<svg xmlns="http://www.w3.org/2000/svg"/>', "", "image/svg+xml"],
    ["event.ics", "BEGIN:VCALENDAR\r\nEND:VCALENDAR\r\n", "", "text/calendar"],
    ["contact.vcf", "BEGIN:VCARD\r\nEND:VCARD\r\n", "", "text/vcard"],
    ["app.js", "export const x = 1;\n", "", "text/javascript"],
    ["app.ts", "export const x: number = 1;\n", "video/mp2t", "text/plain"],
    ["README", "Studio notes with UTF-8 café.\n", "", "text/plain"],
    ["notes.txt", "hello\n", "application/octet-stream", "text/plain"],
    ["notes.txt", "hello\n", "text/plain; charset=utf-8", "text/plain"],
    ["notes.txt", "hello\n", "not a valid;;;", "text/plain"],
    ["notes.custom", "hello\n", "text/x-custom", "text/x-custom"],
    ["payload", '{"ok":true}', "application/json", "application/json"],
    ["mail.eml", "From: a@example.org\r\n\r\nHello.\r\n", "", "message/rfc822"],
  ])("classifies text file %s (browserType=%j) as %s", (name, content, browserType, want) => {
    expect(detectMediaType(name, encode(content), browserType)).toBe(want);
  });

  it("matches canonical provider media types from document/format_metadata.json", () => {
    interface FormatEntry {
      id: string;
      family: string;
      media_type: string;
      extensions: string[];
      provider: boolean;
    }
    const catalog = JSON.parse(
      readFileSync(resolve(process.cwd(), "../document/format_metadata.json"), "utf8"),
    ) as FormatEntry[];
    const textProviderFamilies = new Set(["text", "structured", "source"]);
    for (const entry of catalog) {
      if (!entry.provider) continue;
      if (!textProviderFamilies.has(entry.family) && entry.id !== "csv" && entry.id !== "eml") {
        continue;
      }
      for (const ext of entry.extensions) {
        expect(detectMediaType(`sample.${ext}`, encode("plain UTF-8 text\n"), "")).toBe(
          entry.media_type,
        );
      }
    }
    expect(detectMediaType("memo.rtf", encode("{\\rtf1\\ansi Hello}"), "")).toBe("application/rtf");
    expect(detectMediaType("empty.rtf", new Uint8Array(0), "")).toBe("application/rtf");
  });

  it("keeps misnamed binary files from being classified as text", () => {
    const pdf = encode("%PDF-1.7\n1 0 obj\n");
    const png = new Uint8Array([0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0x00]);
    const jpeg = new Uint8Array([0xff, 0xd8, 0xff, 0xe0, 0x00, 0x10]);
    const zip = new Uint8Array([0x50, 0x4b, 0x03, 0x04, 0x14, 0x00]);
    const tiff = new Uint8Array([0x49, 0x49, 0x2a, 0x00, 0x08, 0x00]);
    const gzip = new Uint8Array([0x1f, 0x8b, 0x08, 0x00]);
    const nulBinary = new Uint8Array([0x68, 0x69, 0x00, 0x01, 0x02]);
    const invalidUTF8 = new Uint8Array([0xff, 0xfe, 0x80, 0x81]);

    expect(detectMediaType("fake.txt", pdf, "text/plain")).toBe("application/pdf");
    expect(detectMediaType("fake.md", png, "text/markdown")).toBe("image/png");
    expect(detectMediaType("fake.json", jpeg, "application/json")).toBe("image/jpeg");
    expect(detectMediaType("fake.txt", zip, "text/plain")).toBe("application/zip");
    expect(detectMediaType("book.epub", zip, "")).toBe("application/epub+zip");
    expect(detectMediaType("report.docx", zip, "")).toBe(
      "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
    );
    expect(detectMediaType("camera.arw", tiff, "")).toBe("image/x-sony-arw");
    expect(detectMediaType("camera.dng", tiff, "")).toBe("image/x-adobe-dng");
    expect(detectMediaType("camera.cr2", tiff, "")).toBe("image/x-canon-cr2");
    expect(detectMediaType("camera.nef", tiff, "")).toBe("image/x-nikon-nef");
    expect(detectMediaType("scan.tiff", tiff, "")).toBe("image/tiff");
    expect(detectMediaType("archive.gz", gzip, "")).toBe("application/gzip");
    expect(detectMediaType("notes.txt", nulBinary, "text/plain")).toBe("application/octet-stream");
    expect(detectMediaType("notes", nulBinary, "text/plain")).toBe("application/octet-stream");
    expect(detectMediaType("payload", invalidUTF8, "")).toBe("application/octet-stream");
    expect(detectMediaType("camera.raf", nulBinary, "")).toBe("image/x-fuji-raf");
    expect(detectMediaType("opaque.bin", nulBinary, "application/vnd.example.bin")).toBe(
      "application/vnd.example.bin",
    );
  });

  it("handles UTF-8 BOM and multi-byte runes split at the sniff boundary", () => {
    const bomText = new Uint8Array([0xef, 0xbb, 0xbf, ...encode("# Heading\n")]);
    expect(detectMediaType("bom", bomText, "")).toBe("text/plain");

    // 510 ASCII bytes + first 2 bytes of a 4-byte emoji (U+1F600: F0 9F 98 80).
    const splitHead = new Uint8Array(512);
    splitHead.fill(0x61, 0, 510);
    splitHead[510] = 0xf0;
    splitHead[511] = 0x9f;

    // Truncated prefix from a larger file stays valid UTF-8 text.
    expect(detectMediaType("notes", splitHead, "", true)).toBe("text/plain");
    // The exact same incomplete tail in a complete file is invalid UTF-8 binary.
    expect(detectMediaType("notes", splitHead, "", false)).toBe("application/octet-stream");
  });

  it.each([
    ["bank.csv", [0x4d, 0xf6, 0x62, 0x65, 0x6c], "text/csv"],
    ["notes.txt", [0xff, 0xfe, 0x66, 0x00, 0x6f, 0x00], "text/plain"],
  ])("types %s that is not UTF-8 by its extension", (name, bytes, want) => {
    expect(detectMediaType(name, new Uint8Array(bytes), "")).toBe(want);
  });

  it("falls back to extension or browser type for empty files", () => {
    const empty = new Uint8Array(0);
    expect(detectMediaType("empty.md", empty, "")).toBe("text/markdown");
    expect(detectMediaType("empty.yaml", empty, "")).toBe("application/yaml");
    expect(detectMediaType("empty.json", empty, "")).toBe("application/json");
    expect(detectMediaType("empty.txt", empty, "")).toBe("text/plain");
    expect(detectMediaType("empty.eml", empty, "")).toBe("message/rfc822");
    expect(detectMediaType("empty.pdf", empty, "")).toBe("application/pdf");
    expect(detectMediaType("camera.raf", empty, "")).toBe("image/x-fuji-raf");
    expect(detectMediaType("empty", empty, "")).toBe("application/octet-stream");
    expect(detectMediaType("empty.custom", empty, "text/plain")).toBe("text/plain");
  });
});

describe("detectUploadMediaType", () => {
  it("keeps text web archives searchable and recognizes Confluence Word uploads", async () => {
    const archive =
      "Subject: " +
      "page ".repeat(120) +
      "\r\nMIME-Version: 1.0\r\n" +
      'Content-Type: multipart/related; type="text/html";\r\n boundary="----=_Part_1"\r\n\r\n' +
      "------=_Part_1\r\nContent-Type: text/html\r\n\r\n<p>page</p>\r\n------=_Part_1--\r\n";
    for (const name of ["page.mhtml", "page.MHT", "export.DOC"]) {
      await expect(
        detectUploadMediaType(new File([archive], name, { type: "application/msword" })),
      ).resolves.toBe("text/plain");
    }
    await expect(
      detectUploadMediaType(new File([archive + "\x00"], "export.DOC", { type: "application/msword" })),
    ).resolves.toBe("multipart/related");
    await expect(detectUploadMediaType(new File([archive, "\x00"], "image.mht"))).resolves.toBe(
      "multipart/related",
    );
    await expect(detectUploadMediaType(new File([archive], "mail.eml"))).resolves.toBe(
      "message/rfc822",
    );
    expect(detectMediaType("mail.doc", encode("From: sender@example.test\r\n" + archive))).not.toBe(
      "multipart/related",
    );
    expect(
      detectMediaType("plain.doc", encode(archive.split("\r\n\r\n")[0]! + "\r\n\r\nplain")),
    ).not.toBe("multipart/related");
    const word = new Uint8Array([0xd0, 0xcf, 0x11, 0xe0, 0xa1, 0xb1, 0x1a, 0xe1]);
    expect(detectMediaType("word.doc", word)).toBe("application/msword");
  });

  it("keeps extensionless logs searchable with a late control byte", async () => {
    const log = new File(["a".repeat(700) + "\x00"], "log");
    await expect(detectUploadMediaType(log)).resolves.toBe("text/plain");
  });

  it("recognizes a late PDF header only in a PDF upload", async () => {
    const data = " ".repeat(1019) + "%PDF-1.7\n";
    await expect(detectUploadMediaType(new File([data], "report.PDF"))).resolves.toBe(
      "application/pdf",
    );
    await expect(detectUploadMediaType(new File(["see %PDF-1.7\n"], "notes.txt"))).resolves.toBe(
      "text/plain",
    );
  });

  it("sniffs a File without a browser type, including files larger than the sniff window", async () => {
    const markdown = new File(["# Quarterly notes\n\nzebra census\n"], "notes.md");
    expect(markdown.type).toBe("");
    await expect(detectUploadMediaType(markdown)).resolves.toBe("text/markdown");

    const largeWithSplitEmoji = new File(["a".repeat(510) + "🙂 trailing text"], "README");
    expect(largeWithSplitEmoji.type).toBe("");
    await expect(detectUploadMediaType(largeWithSplitEmoji)).resolves.toBe("text/plain");
  });

  it("aborts when given an aborted signal", async () => {
    const controller = new AbortController();
    controller.abort();
    await expect(
      detectUploadMediaType(new File(["hello"], "notes.txt"), controller.signal),
    ).rejects.toMatchObject({ name: "AbortError" });
  });
});
