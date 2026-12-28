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

// The browser and the server can replace a font that the PDF doesn't embed with
// different ones. A rectangle over a word on the screen then covers other
// letters in the redacted PDF. The letters line up when the middle of each
// server letter is inside the same letter on the screen, because redaction also
// removes the letters that a rectangle only touches.
export function lettersLineUp(
  prep: RedactionPreparation,
  index: number,
  page: ReaderPage,
  shown: PageLetter[],
) {
  const text = new TextEncoder().encode(prep.map.text),
    decoder = new TextDecoder(),
    byChar = new Map<string | undefined, PageLetter[]>();
  for (const letter of shown) {
    const same = byChar.get(letter.char);
    if (same) same.push(letter);
    else byChar.set(letter.char, [letter]);
  }
  return prep.map.atoms.every((atom) => {
    const box = atom.boxes.find((b) => b.page === index + 1);
    const [char] = decoder.decode(text.subarray(atom.span.start, atom.span.end));
    if (!box || !char || space.test(char)) return true;
    const { x, y, width, height } = overlayBox(box, page, prep.frames[index]!);
    const middle = { x: x + width / 2, y: y + height / 2 };
    return (byChar.get(char) ?? shown).some(
      (letter) =>
        middle.x >= letter.x &&
        middle.x <= letter.x + letter.width &&
        middle.y >= letter.y &&
        middle.y <= letter.y + letter.height,
    );
  });
}
