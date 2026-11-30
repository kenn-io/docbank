import { readFileSync } from "node:fs";
import { expect, it } from "vite-plus/test";
import {
  decodePreparation,
  decodeExpansion,
  decodeRedactionMasks,
  maxRedactionMaskBytes,
  parseRedactionMasksFile,
  textMaskPages,
} from "./redaction.js";
import type { RedactionPreparation, RedactionMask } from "./generated/docbank.js";

const fixture = JSON.parse(
  readFileSync("../cmd/docbank/testdata/redaction-preparation.json", "utf8"),
) as RedactionPreparation;
it("binds prepared frames and evidence to the selected source before masks can be edited", () => {
  expect(decodePreparation(fixture, fixture.selection).map.text).toBe("SECRET KEEP SECRET");
  const changed = structuredClone(fixture);
  changed.frames[0]!.width++;
  expect(() => decodePreparation(changed, fixture.selection)).toThrow();
  expect(() => decodePreparation({ ...fixture, unexpected: true }, fixture.selection)).toThrow();
  expect(() => decodePreparation(fixture, { ...fixture.selection, node_id: 999 })).toThrow();
});
it("accepts only the resolver's proposal for a mask in this generation and map", () => {
  const id = "00000000-0000-4000-8000-000000000001";
  const mask: RedactionMask = {
    id,
    selector: { kind: "page", map_sha256: fixture.map.sha256, pages: [1] },
  };
  const expanded = {
    kind: "rectangle",
    map_sha256: fixture.map.sha256,
    boxes: [
      {
        page: 1,
        frame_sha256: fixture.map.pages[0]!.frame_sha256,
        x0: 9000,
        y0: 7800,
        x1: 17000,
        y1: 11000,
      },
    ],
  };
  const problem = {
    code: "selection_expansion_required",
    decision_ids: [id],
    expanded,
    expanded_map_sha256: fixture.map.sha256,
    expanded_boxes: expanded.boxes,
  };
  expect(decodeExpansion(problem, fixture, [mask])).toEqual({ id, selector: expanded });
  expect(() =>
    decodeExpansion(
      { ...problem, decision_ids: ["00000000-0000-4000-8000-000000000002"] },
      fixture,
      [mask],
    ),
  ).toThrow();
  expect(() =>
    decodeExpansion({ ...problem, expanded_map_sha256: "0".repeat(64) }, fixture, [mask]),
  ).toThrow();
  expect(() =>
    decodeExpansion(
      { ...problem, expanded: { ...expanded, boxes: [{ ...expanded.boxes[0], x1: 999999 }] } },
      fixture,
      [mask],
    ),
  ).toThrow();
});
it("accepts a checked text expansion or the server's explicit multi-span rectangle", () => {
  const id = "00000000-0000-4000-8000-000000000001";
  const mask: RedactionMask = {
    id,
    selector: { kind: "text", map_sha256: fixture.map.sha256, span: { start: 0, end: 6 } },
  };
  const box = fixture.map.atoms[0]!.boxes[0]!;
  const proposal = {
    code: "selection_expansion_required",
    decision_ids: [id],
    expanded_map_sha256: fixture.map.sha256,
    expanded_spans: [{ start: 0, end: 7 }],
    expanded_boxes: [box],
    expanded: { kind: "text", map_sha256: fixture.map.sha256, span: { start: 0, end: 7 } },
  };
  expect(decodeExpansion(proposal, fixture, [mask]).selector).toEqual(proposal.expanded);
  const disjoint = {
    ...proposal,
    expanded: null,
    expanded_spans: [
      { start: 0, end: 6 },
      { start: 7, end: 8 },
    ],
  };
  expect(decodeExpansion(disjoint, fixture, [mask]).selector).toEqual({
    kind: "rectangle",
    map_sha256: fixture.map.sha256,
    boxes: [box],
  });
  expect(() =>
    decodeExpansion({ ...disjoint, expanded_spans: [{ start: 7, end: 8 }] }, fixture, [mask]),
  ).toThrow();
  expect(() =>
    decodeExpansion(
      { ...disjoint, expanded_boxes: [{ ...box, frame_sha256: "0".repeat(64) }] },
      fixture,
      [mask],
    ),
  ).toThrow();
  expect(() =>
    decodeExpansion(
      { ...proposal, expanded: { ...proposal.expanded, unexpected: true } },
      fixture,
      [mask],
    ),
  ).toThrow();
  expect(() =>
    decodeExpansion(
      { ...proposal, expanded: { ...proposal.expanded, span: { start: 0, end: 999999 } } },
      fixture,
      [mask],
    ),
  ).toThrow();
});

it("decodes valid text, rectangle, and page mask files for the prepared PDF", () => {
  const box = fixture.map.atoms[0]!.boxes[0]!;
  const masks: RedactionMask[] = [
    {
      id: "11111111-1111-4111-8111-111111111111",
      selector: { kind: "text", map_sha256: fixture.map.sha256, span: { start: 0, end: 6 } },
    },
    {
      id: "22222222-2222-4222-8222-222222222222",
      selector: { kind: "rectangle", map_sha256: fixture.map.sha256, boxes: [box] },
    },
    {
      id: "33333333-3333-4333-8333-333333333333",
      selector: { kind: "page", map_sha256: fixture.map.sha256, pages: [1] },
    },
  ];
  const bytes = new TextEncoder().encode(JSON.stringify(masks, null, 2));
  expect(parseRedactionMasksFile(bytes, fixture)).toEqual(masks);
  expect(textMaskPages(fixture, { start: 0, end: 6 })).toEqual([1]);
});

it("rejects mask files bound to another PDF, malformed selectors, or over-budget inputs", () => {
  const box = fixture.map.atoms[0]!.boxes[0]!;
  const validText: RedactionMask = {
    id: "11111111-1111-4111-8111-111111111111",
    selector: { kind: "text", map_sha256: fixture.map.sha256, span: { start: 0, end: 6 } },
  };
  expect(() =>
    decodeRedactionMasks(
      [{ ...validText, selector: { ...validText.selector, map_sha256: "0".repeat(64) } }],
      fixture,
    ),
  ).toThrow("different PDF or version");
  expect(() =>
    decodeRedactionMasks(
      [
        {
          id: "22222222-2222-4222-8222-222222222222",
          selector: {
            kind: "rectangle",
            map_sha256: fixture.map.sha256,
            boxes: [{ ...box, frame_sha256: "0".repeat(64) }],
          },
        },
      ],
      fixture,
    ),
  ).toThrow("different PDF or version");
  expect(() =>
    decodeRedactionMasks(
      [
        {
          id: "22222222-2222-4222-8222-222222222222",
          selector: {
            kind: "rectangle",
            map_sha256: fixture.map.sha256,
            boxes: [{ ...box, x1: fixture.map.pages[0]!.width + 1 }],
          },
        },
      ],
      fixture,
    ),
  ).toThrow("outside its page bounds");
  expect(() =>
    decodeRedactionMasks(
      [
        {
          id: "33333333-3333-4333-8333-333333333333",
          selector: { kind: "page", map_sha256: fixture.map.sha256, pages: [1, 1] },
        },
      ],
      fixture,
    ),
  ).toThrow();
  expect(() =>
    decodeRedactionMasks(
      [
        {
          id: "33333333-3333-4333-8333-333333333333",
          selector: { kind: "page", map_sha256: fixture.map.sha256, pages: [2] },
        },
      ],
      fixture,
    ),
  ).toThrow();
  expect(() => decodeRedactionMasks([validText, validText], fixture)).toThrow("duplicate mask IDs");
  expect(() =>
    decodeRedactionMasks([{ ...validText, id: "AAAAAAAA-AAAA-4AAA-8AAA-AAAAAAAAAAAA" }], fixture),
  ).toThrow("UUIDv4");
  expect(() => decodeRedactionMasks([{ ...validText, extra: true }], fixture)).toThrow();
  expect(() =>
    decodeRedactionMasks(
      [
        {
          id: validText.id,
          selector: { kind: "paragraph", map_sha256: fixture.map.sha256, unit_id: "p1" },
        },
      ],
      fixture,
    ),
  ).toThrow("unsupported selector kind");
  expect(() => decodeRedactionMasks([], fixture)).toThrow("at least one mask");
  expect(() => decodeRedactionMasks({}, fixture)).toThrow("JSON array");
  expect(() => parseRedactionMasksFile(new Uint8Array(maxRedactionMaskBytes + 1), fixture)).toThrow(
    "1 MiB",
  );
  expect(() => parseRedactionMasksFile(new Uint8Array([0xff, 0xfe]), fixture)).toThrow("UTF-8");
  expect(() => parseRedactionMasksFile(new TextEncoder().encode("{bad"), fixture)).toThrow(
    "valid JSON",
  );
  // Multi-byte UTF-8 boundary check: "é" is 2 bytes [0xc3, 0xa9]; byte offset 1 splits it.
  const utf8Prep = structuredClone(fixture);
  utf8Prep.map.text = "é";
  expect(() =>
    decodeRedactionMasks(
      [
        {
          id: validText.id,
          selector: { kind: "text", map_sha256: utf8Prep.map.sha256, span: { start: 0, end: 1 } },
        },
      ],
      utf8Prep,
    ),
  ).toThrow("invalid text span");
  expect(
    decodeRedactionMasks(
      [
        {
          id: validText.id,
          selector: { kind: "text", map_sha256: utf8Prep.map.sha256, span: { start: 0, end: 2 } },
        },
      ],
      utf8Prep,
    ),
  ).toHaveLength(1);
});

it("accepts multi-page text expansions for imported cross-page text masks", () => {
  const page1 = fixture.map.pages[0]!;
  const frame2 = "b".repeat(64);
  const box1 = fixture.map.atoms[0]!.boxes[0]!;
  const box2 = { ...box1, page: 2, frame_sha256: frame2 };
  const multiPage = structuredClone(fixture);
  multiPage.map.text = "PAGE1éPAGE2";
  multiPage.map.pages = [
    { ...page1, number: 1, span: { start: 0, end: 7 } },
    { ...page1, number: 2, frame_sha256: frame2, span: { start: 7, end: 12 } },
  ];
  multiPage.frames = [multiPage.frames[0]!, { ...multiPage.frames[0]!, page: 2 }];

  const id = "11111111-1111-4111-8111-111111111111";
  const imported = decodeRedactionMasks(
    [
      {
        id,
        selector: { kind: "text", map_sha256: multiPage.map.sha256, span: { start: 4, end: 10 } },
      },
    ],
    multiPage,
  );
  expect(textMaskPages(multiPage, imported[0]!.selector.span!)).toEqual([1, 2]);

  // Single contiguous expansion across pages.
  const contiguous = {
    code: "selection_expansion_required",
    decision_ids: [id],
    expanded_map_sha256: multiPage.map.sha256,
    expanded_spans: [{ start: 0, end: 12 }],
    expanded_boxes: [box1, box2],
    expanded: { kind: "text", map_sha256: multiPage.map.sha256, span: { start: 0, end: 12 } },
  };
  expect(decodeExpansion(contiguous, multiPage, imported)).toEqual({
    id,
    selector: contiguous.expanded,
  });

  // Multi-span expansion with genuinely disjoint spans (matching unionSpansBounded output).
  const unionExpanded = {
    code: "selection_expansion_required",
    decision_ids: [id],
    expanded_map_sha256: multiPage.map.sha256,
    expanded_spans: [
      { start: 0, end: 10 },
      { start: 11, end: 12 },
    ],
    expanded_boxes: [box1, box2],
    expanded: null,
  };
  expect(decodeExpansion(unionExpanded, multiPage, imported)).toEqual({
    id,
    selector: {
      kind: "rectangle",
      map_sha256: multiPage.map.sha256,
      boxes: [box1, box2],
    },
  });

  // Reject a split UTF-8 byte boundary ("é" occupies bytes 5..7).
  expect(() =>
    decodeExpansion(
      {
        ...contiguous,
        expanded: { kind: "text", map_sha256: multiPage.map.sha256, span: { start: 0, end: 6 } },
      },
      multiPage,
      imported,
    ),
  ).toThrow();

  // Reject multi-span expansions that leave a gap inside the original span.
  expect(() =>
    decodeExpansion(
      {
        ...unionExpanded,
        expanded_spans: [
          { start: 0, end: 5 },
          { start: 7, end: 12 },
        ],
      },
      multiPage,
      imported,
    ),
  ).toThrow();

  // Preserve frame binding checks across pages.
  expect(() =>
    decodeExpansion(
      {
        ...unionExpanded,
        expanded_boxes: [box1, { ...box2, frame_sha256: "0".repeat(64) }],
      },
      multiPage,
      imported,
    ),
  ).toThrow();
});
