import { expect, it } from "vite-plus/test";
import { markText } from "./textMarks.js";

it("uses deterministic source priority for overlaps and preserves UTF-16 offsets", () => {
  const result = markText("😀ALPHA alphabet", {
    find: "😀a",
    highlightTerms: [
      { text: "alphabet", color: "#00ff00" },
      { text: "alpha", color: "#ff0000" },
    ],
    queryTerms: ["alpha"],
  });

  expect(
    result.matches.map(({ start, end, source, text }) => ({ start, end, source, text })),
  ).toEqual([
    { start: 0, end: 3, source: "find", text: "😀A" },
    { start: 8, end: 16, source: "highlight", text: "alphabet" },
  ]);
  expect(result.segments.map((segment) => segment.text).join("")).toBe("😀ALPHA alphabet");
});

it("finds words whatever their case and accents and marks whole original letters", () => {
  const marked = (text: string, find: string) =>
    markText(text, { find }).matches.map((match) => match.text);

  expect(marked("Müller and Muller", "muller")).toEqual(["Müller", "Muller"]);
  expect(marked("Mu\u0308ller", "müller")).toEqual(["Mu\u0308ller"]);
  expect(marked("Straße 12", "strasse")).toEqual(["Straße"]);
  expect(marked("Maß", "s")).toEqual(["ß"]);
  expect(marked("Straße, then STRASSE", "e, then")).toEqual(["e, then"]);
  expect(marked("Зайка", "и")).toEqual([]);
  expect(marked("Зайка", "й")).toEqual(["й"]);
});

it("keeps the next match when the first ends partway through a folded ß", () => {
  const result = markText("sßss", { find: "ss" });
  expect(result.matches.map(({ start, end, text }) => ({ start, end, text }))).toEqual([
    { start: 0, end: 2, text: "sß" },
    { start: 2, end: 4, text: "ss" },
  ]);
});

it("keeps saved highlight terms literal", () => {
  const result = markText("Cafe\u0301 CAFÉ", {
    highlightTerms: [{ text: "café", color: "#00ff00" }],
  });
  expect(result.matches.map(({ start, end, text }) => ({ start, end, text }))).toEqual([
    { start: 6, end: 10, text: "CAFÉ" },
  ]);
});

it("bounds matches without fabricating partial success", () => {
  const result = markText("x ".repeat(5_010), { queryTerms: ["x"] });
  expect(result.matches).toHaveLength(5_000);
  expect(result.truncated).toBe(true);
});
