import { expect, it } from "vite-plus/test";
import type { RedactionPreparation } from "./generated/docbank.js";
import { lettersLineUp } from "./pdfLetterPositions.js";

const page = {
  index: 0,
  rotation: 0,
  size: { width: 72, height: 72 },
  boxes: {
    media: { left: 0, bottom: 0, right: 72, top: 72 },
    crop: { left: 0, bottom: 0, right: 72, top: 72 },
  },
};
// One inch is 72 points in the reader and 10,000 units on the server.
const unit = 10000 / 72;
const place = (text: string, width: number, start = 0) =>
  Array.from(text).map((char, i) => ({ char, x: start + i * width, y: 10, width, height: 12 }));
function prepared(letters: ReturnType<typeof place>) {
  return {
    frames: [
      {
        page: 1,
        width: 10000,
        height: 10000,
        transform: [1, 0, 0, -1, 0, 720000].map((numerator) => ({ numerator, denominator: 72 })),
      },
    ],
    map: {
      gaps: [] as unknown[],
      text: letters.map((l) => l.char).join(""),
      atoms: letters.map((l, i) => ({
        span: { start: i, end: i + 1 },
        boxes: [
          {
            page: 1,
            x0: l.x * unit,
            y0: (l.y + 2) * unit,
            x1: (l.x + l.width) * unit,
            y1: (l.y + 10) * unit,
          },
        ],
      })),
    },
  } as unknown as RedactionPreparation;
}

it("accepts only letters that a rectangle on the screen would also cover on the server", () => {
  const text = "by Ms Ito",
    server = prepared(place(text, 6));
  expect(lettersLineUp(server, 0, page, place(text, 6))).toBe(true);
  expect(lettersLineUp(server, 0, page, place(text, 5.8)), "a small difference").toBe(true);
  expect(lettersLineUp(server, 0, page, place(text, 5)), "a narrower font").toBe(false);
  expect(lettersLineUp(server, 0, page, place(text, 6, 6)), "one letter further").toBe(false);
  expect(lettersLineUp(server, 0, page, []), "no text on the screen").toBe(false);
  const unpaired = place(text, 6)
    .filter((l) => l.char !== " ")
    .map((l) => ({ ...l, char: undefined }));
  expect(lettersLineUp(server, 0, page, unpaired)).toBe(true);

  // Repeated letters must not vouch for each other.
  const same = prepared(place("AAAAAAAAA", 6));
  expect(lettersLineUp(same, 0, page, place("AAAAAAAAA", 6))).toBe(true);
  expect(lettersLineUp(same, 0, page, place("AAAAAAAAA", 7)), "a wider font").toBe(false);
  expect(lettersLineUp(same, 0, page, place("AAAAAAAAAA", 6)), "a letter too many").toBe(false);
  const cropped = [...place("AAAAAAAAA", 6), ...place("A", 6, 70), ...place("A", 6, -5)];
  expect(lettersLineUp(same, 0, page, cropped), "letters outside the page").toBe(true);
  same.map.gaps = [
    { anchor: 9, box: { ...same.map.atoms[8]!.boxes[0]!, x0: 54 * unit, x1: 60 * unit } },
  ];
  expect(lettersLineUp(same, 0, page, place("AAAAAAAAAA", 6)), "a coverage gap").toBe(true);
});
