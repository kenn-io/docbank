import { highlightSetFingerprint, type HighlightSet } from "../query.js";

export async function reviewHighlights(createdAt: string) {
  const payload: HighlightSet = { v: 1, terms: [{ text: "evidence", color: "#ffcc00" }] };
  return {
    id: "44444444-4444-4444-8444-444444444444",
    name: "Review terms",
    description: "Synthetic highlights",
    kind: "highlight_set",
    payload,
    fingerprint: await highlightSetFingerprint(payload),
    revision: 1,
    created_at: createdAt,
    updated_at: createdAt,
  };
}

export function unconfiguredRendition(source: {
  node_id: number;
  revision: number;
  version_id: string;
  blob_hash: string;
  size: number;
  media_type: string;
}) {
  return Response.json({
    state: "unconfigured",
    source,
    profile: { name: "", configuration: "unconfigured", fingerprint: "" },
    generation_id: "",
    attachment_id: "",
    build_id: "",
  });
}
