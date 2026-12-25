import { foldText } from "@kenn-io/kit-ui";
import type { HighlightTerm } from "./query.js";

export type TextMarkSource = "find" | "highlight" | "query";

export interface TextMatch {
  start: number;
  end: number;
  text: string;
  source: TextMarkSource;
  color: string;
}

export interface TextSegment {
  text: string;
  match?: TextMatch & { index: number };
}

export interface TextMarkResult {
  segments: TextSegment[];
  matches: TextMatch[];
  truncated: boolean;
}

interface MarkOptions {
  find?: string;
  highlightTerms?: HighlightTerm[];
  queryTerms?: string[];
}

interface Candidate extends TextMatch {
  priority: number;
}

const maxMatches = 5_000;
const maxCandidatesPerTerm = maxMatches + 1;

export function markText(text: string, options: MarkOptions): TextMarkResult {
  const terms: { text: string; color: string; source: TextMarkSource; priority: number }[] = [];
  if (options.find)
    terms.push({ text: options.find, color: "#f97316", source: "find", priority: 0 });
  for (const [index, term] of (options.highlightTerms ?? []).entries()) {
    terms.push({ ...term, source: "highlight", priority: 100 + index });
  }
  for (const [index, term] of (options.queryTerms ?? []).entries()) {
    terms.push({ text: term, color: "#facc15", source: "query", priority: 200 + index });
  }

  const candidates: Candidate[] = [];
  for (const term of terms) {
    if ([...term.text].length < 1 || [...term.text].length > 256) continue;
    // Saved highlight lists are literal text; typed words follow the matching rule.
    const ranges = term.source === "highlight" ? literalRanges : foldedRanges;
    let count = 0;
    for (const [start, end] of ranges(text, term.text)) {
      candidates.push({
        start,
        end,
        text: text.slice(start, end),
        source: term.source,
        color: term.color,
        priority: term.priority,
      });
      if (++count >= maxCandidatesPerTerm) break;
    }
  }
  candidates.sort(
    (left, right) =>
      left.start - right.start || left.priority - right.priority || right.end - left.end,
  );

  const matches: TextMatch[] = [];
  let cursor = 0;
  let truncated = false;
  for (const candidate of candidates) {
    if (candidate.start < cursor) continue;
    if (matches.length === maxMatches) {
      truncated = true;
      break;
    }
    const { priority: _priority, ...match } = candidate;
    matches.push(match);
    cursor = match.end;
  }

  const segments: TextSegment[] = [];
  cursor = 0;
  matches.forEach((match, index) => {
    if (match.start > cursor) segments.push({ text: text.slice(cursor, match.start) });
    segments.push({ text: text.slice(match.start, match.end), match: { ...match, index } });
    cursor = match.end;
  });
  if (cursor < text.length || segments.length === 0) segments.push({ text: text.slice(cursor) });
  return { segments, matches, truncated };
}

function* literalRanges(text: string, term: string): Generator<[number, number]> {
  const expression = new RegExp(term.replace(/[.*+?^${}()|[\]\\]/g, "\\$&"), "giu");
  for (const match of text.matchAll(expression)) yield [match.index, match.index + match[0].length];
}

// Ranges in the original text whose folded form holds the folded term, widened
// to whole letters.
function* foldedRanges(text: string, term: string): Generator<[number, number]> {
  const needle = foldText(term);
  if (!needle) return;
  const { folded, starts, ends } = foldDocument(text);
  let previousEnd = 0;
  for (let at = folded.indexOf(needle); at >= 0; at = folded.indexOf(needle, at + needle.length)) {
    const last = at + needle.length - 1;
    const start = starts ? starts[at]! : at;
    // One letter can fold to several, such as ß to ss.
    if (start < previousEnd) continue;
    previousEnd = ends ? ends[last]! : last + 1;
    yield [start, previousEnd];
  }
}

interface FoldedDocument {
  text: string;
  folded: string;
  // The original letter behind each folded code unit. ASCII text keeps its offsets.
  starts?: number[];
  ends?: number[];
}

const graphemes = new Intl.Segmenter(undefined, { granularity: "grapheme" });
// Each keystroke in Find marks the same text again, so keep its folded form.
let lastFolded: FoldedDocument | undefined;

function foldDocument(text: string): FoldedDocument {
  if (lastFolded?.text === text) return lastFolded;
  if (!/[\u0080-\uffff]/.test(text)) return (lastFolded = { text, folded: text.toLowerCase() });
  const parts: string[] = [];
  const starts: number[] = [];
  const ends: number[] = [];
  const known = new Map<string, string>();
  for (const { segment, index } of graphemes.segment(text)) {
    let part = known.get(segment);
    if (part === undefined) known.set(segment, (part = foldText(segment)));
    parts.push(part);
    for (let unit = 0; unit < part.length; unit++) {
      starts.push(index);
      ends.push(index + segment.length);
    }
  }
  return (lastFolded = { text, folded: parts.join(""), starts, ends });
}
