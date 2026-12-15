import type { DocumentSearchRequestMode, ProcessingProfileSummary } from "./generated/docbank.js";

export type NaturalSearchMode = "names" | "auto";

export interface NaturalSearchRequestMode {
  mode: DocumentSearchRequestMode;
  binding_id?: string;
}

export const pdfTextProfile = "docbank-pdf-text";
export const meaningSkipsPDFsNote = "PDFs aren't covered by search by meaning yet.";
export const meaningIndexDown = "The meaning search index is unavailable";

function naturalQueryBindings(profile: ProcessingProfileSummary): string[] {
  return profile.query_embedding_bindings ?? profile.embedding_bindings;
}

// Whether the binding search queries never sees a PDF.
export function meaningSkipsPDFs(profile: ProcessingProfileSummary | undefined): boolean {
  return !!profile?.pdf_skipping_bindings?.includes(naturalQueryBindings(profile)[0] ?? "");
}

export function selectNaturalSearchProfile(
  profiles: ProcessingProfileSummary[],
): ProcessingProfileSummary | undefined {
  return [...profiles]
    .sort((left, right) => left.name.localeCompare(right.name))
    .find((profile) => naturalQueryBindings(profile).length > 0);
}

export function naturalSearchPlaceholder(syntax: "simple" | "advanced"): string {
  return syntax === "advanced" ? "name:invoice AND tag:urgent" : "Search names and text";
}

export function naturalSearchRequest(
  mode: NaturalSearchMode,
  profile: ProcessingProfileSummary,
): NaturalSearchRequestMode | undefined {
  if (mode === "names") return undefined;
  return { mode: "hybrid", binding_id: naturalQueryBindings(profile)[0] };
}

export function naturalSearchRerank(
  profile: ProcessingProfileSummary | undefined,
  mode: NaturalSearchMode,
  enabled: boolean,
): boolean | undefined {
  return enabled && mode !== "names" && profile?.reranking_available ? true : undefined;
}

function evidenceKindLabel(kind: string): string {
  switch (kind) {
    case "node_name":
      return "Name";
    case "content_blob":
      return "Text";
    case "rendition_segment":
      return "Document text";
    case "embedding":
      return "Semantic";
    default:
      return "Evidence";
  }
}

export function evidenceKindLabels(kinds: string[]): string[] {
  return [...new Set(kinds)].map(evidenceKindLabel);
}

export function rerankingNote(outcome: string, cause = ""): string {
  switch (outcome) {
    case "applied":
      return "Reranked results applied.";
    case "skipped":
      return "Reranking skipped because no candidates were available.";
    case "degraded":
      return `Reranking unavailable (${cause || "provider unavailable"}). Base results remain.`;
    default:
      return "Reranking failed. Base results remain.";
  }
}

export function naturalSearchFallbackNote(cause: string): string {
  const detail = cause.trim().slice(0, 128);
  return detail
    ? `Natural-language search unavailable: ${detail}. Showing names and text.`
    : "Natural-language search unavailable. Showing names and text.";
}
