import type { RedactionPreparation } from "./generated/docbank.js";
import { overlayBox, type ReaderPage } from "./pdfReviewGeometry.js";

export interface PageLetter {
  // Undefined when the reader's text and letter boxes cannot be paired.
  char?: string;
  x: number;
  y: number;
  width: number;
  height: number;
}
const space = /^\p{White_Space}*$/u;

type Point = { x: number; y: number };
const inside = (point: Point, box: Point & { width: number; height: number }) =>
  point.x >= box.x &&
  point.x <= box.x + box.width &&
  point.y >= box.y &&
  point.y <= box.y + box.height;
const middle = (box: Point & { width: number; height: number }) => ({
  x: box.x + box.width / 2,
  y: box.y + box.height / 2,
});

// The browser and the server can replace a font that the PDF doesn't embed with
// different ones. A rectangle over a word on the screen then covers other
// letters in the redacted PDF. The letters line up when each server letter has
// its middle inside a letter of its own on the screen, because redaction also
// removes the letters that a rectangle only touches. A letter on the screen that
// is left over must be where the server has other content, such as a ligature or
// a coverage gap, or outside the visible page.
export function lettersLineUp(
  prep: RedactionPreparation,
  index: number,
  page: ReaderPage,
  shown: PageLetter[],
) {
  const text = new TextEncoder().encode(prep.map.text),
    decoder = new TextDecoder(),
    frame = prep.frames[index]!,
    letters = shown.filter((l) => !l.char || !space.test(l.char)),
    unclaimed = new Set(letters),
    content = prep.map.gaps
      .filter((gap) => gap.box.page === index + 1)
      .map((gap) => overlayBox(gap.box, page, frame));
  const byChar = new Map<string | undefined, PageLetter[]>();
  for (const letter of letters) {
    const same = byChar.get(letter.char);
    if (same) same.push(letter);
    else byChar.set(letter.char, [letter]);
  }
  for (const atom of prep.map.atoms) {
    const box = atom.boxes.find((b) => b.page === index + 1);
    const [char] = decoder.decode(text.subarray(atom.span.start, atom.span.end));
    if (!box || !char || space.test(char)) continue;
    const placed = overlayBox(box, page, frame),
      point = middle(placed);
    const distance = (l: PageLetter) => Math.hypot(middle(l).x - point.x, middle(l).y - point.y);
    let own: PageLetter | undefined;
    for (const letter of byChar.get(char) ?? letters)
      if (
        unclaimed.has(letter) &&
        inside(point, letter) &&
        (!own || distance(letter) < distance(own))
      )
        own = letter;
    if (!own) return false;
    unclaimed.delete(own);
    content.push(placed);
  }
  const visible = { x: 0, y: 0, ...page.size };
  return [...unclaimed].every(
    (letter) =>
      !inside(middle(letter), visible) || content.some((box) => inside(middle(letter), box)),
  );
}
