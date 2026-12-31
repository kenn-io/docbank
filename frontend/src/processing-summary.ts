import type { ProcessingFlowHop, ProcessingPlan } from "./generated/docbank.js";

export type ProcessingPurpose = "extract" | "transcribe" | "describe" | "detect" | "index";

export const processingSetupURL = "https://docbank.ai/docs/configuration/";

export const purposeLabels: Record<
  ProcessingPurpose,
  { title: string; running: string; done: string }
> = {
  extract: {
    title: "Extract text",
    running: "Extracting…",
    done: "Text extracted.",
  },
  transcribe: {
    title: "Transcribe",
    running: "Transcribing…",
    done: "Transcribed.",
  },
  describe: {
    title: "Describe photo",
    running: "Describing…",
    done: "Suggestion ready.",
  },
  detect: { title: "Find faces", running: "Finding faces…", done: "Face scan finished." },
  index: { title: "Index for search", running: "Indexing…", done: "Indexed." },
};

const photoPurposes: Record<string, ProcessingPurpose> = {
  "compatible-vision.detect-faces-v1": "detect",
};

export function processingPurpose(plan: ProcessingPlan, mediaType?: string): ProcessingPurpose {
  const rendition = plan.flow.find((hop) => hop.capability === "rendition");
  if (!rendition) return "index";
  if (rendition.input_classes.includes("derived_upload"))
    return photoPurposes[rendition.provider_id] ?? "describe";
  return mediaType?.startsWith("audio/") ? "transcribe" : "extract";
}

const providerNames: Record<string, string> = {
  docling: "Docling",
  mistral: "Mistral",
  "openai-compatible": "an OpenAI-compatible service",
  "compatible-vision": "a vision service",
  voyage: "Voyage",
};

/** Descriptor IDs whose name differs from their family's. */
const exactProviderNames: Record<string, string> = {
  "docbank.conversion-worker-v1": "the worker",
};

/** Names a provider by its exact descriptor ID, else by its family prefix. */
function providerName(providerID: string): string {
  const exact = exactProviderNames[providerID];
  if (exact) return exact;
  const family = providerID.split(".")[0] ?? providerID;
  return providerNames[family] ?? family;
}

function endpointHost(endpoint: string): string {
  try {
    return new URL(endpoint).host || endpoint;
  } catch {
    return endpoint;
  }
}

const inputWords: Record<string, string> = {
  original_file: "this file",
  original_file_automatic: "eligible MP4 originals throughout this vault, automatically,",
  filename: "its name",
  derived_upload: "a small preview",
  rendition_chunk: "this file's text",
  query_text: "your searches",
  query_and_excerpt: "your searches with matching excerpts",
};

function joinWords(words: string[]): string {
  if (words.length <= 1) return words[0] ?? "";
  if (words.length === 2) return `${words[0]} and ${words[1]}`;
  return `${words.slice(0, -1).join(", ")}, and ${words.at(-1)}`;
}

interface Destination {
  name: string;
  host: string;
  boundary: string;
  sends: string[];
}

/** Groups every hop that leaves this process by where it goes. */
export function externalDestinations(plan: ProcessingPlan): Destination[] {
  const destinations = new Map<string, Destination>();
  for (const hop of plan.flow) {
    if (hop.trust_boundary === "local_process") continue;
    const name = providerName(hop.provider_id);
    const host = endpointHost(hop.runtime_disclosure.endpoint);
    const key = `${name}\0${host}\0${hop.trust_boundary}`;
    const destination = destinations.get(key) ?? {
      name,
      host,
      boundary: hop.trust_boundary,
      sends: [],
    };
    for (const input of hopInputs(hop)) {
      const word = inputWords[input] ?? input.replaceAll("_", " ");
      if (!destination.sends.includes(word)) destination.sends.push(word);
    }
    destinations.set(key, destination);
  }
  return [...destinations.values()];
}

function hopInputs(hop: ProcessingFlowHop): string[] {
  return hop.disclose_filename && !hop.input_classes.includes("filename")
    ? [...hop.input_classes, "filename"]
    : hop.input_classes;
}

/** One sentence per place data goes; local-only plans say nothing leaves. */
export function whereSentences(plan: ProcessingPlan): string[] {
  const destinations = externalDestinations(plan);
  if (destinations.length === 0) return ["Runs on this computer. Nothing leaves Docbank."];
  return destinations.map((destination) => {
    const place =
      destination.boundary === "operator_network"
        ? `${destination.name} on your network (${destination.host})`
        : `${destination.name} (${destination.host})`;
    return `Sends ${joinWords(destination.sends)} to ${place}.`;
  });
}

const keptByPurpose: Partial<Record<ProcessingPurpose, string>> = {
  describe: "Saves a suggested caption and tags for you to review.",
  detect: "Saves face boxes and measurements in the vault and its backups.",
};

export function keptSentence(plan: ProcessingPlan, purpose: ProcessingPurpose): string {
  if (keptByPurpose[purpose]) return keptByPurpose[purpose];
  const kept: string[] = [];
  if (plan.retained_classes.includes("sanitized_markdown"))
    kept.push(purpose === "transcribe" ? "the transcript" : "the extracted text");
  else if (plan.retained_classes.includes("normalized_evidence")) kept.push("a search index");
  if (plan.retained_classes.includes("embedding_vector_set")) kept.push("search vectors");
  if (kept.length === 0) return "Saves nothing after the run.";
  return `Saves ${joinWords(kept)} in the vault and its backups.`;
}

export function consentLabel(profile: string, plan: ProcessingPlan): string {
  const names = [...new Set(externalDestinations(plan).map((destination) => destination.name))];
  if (names.length === 0) return `Allow “${profile}” to process documents in this vault`;
  return `Allow “${profile}” to send documents from this vault to ${joinWords(names)}`;
}

const ineligibleReasons: Record<string, string> = {
  empty_source: "This file is empty.",
  source_bytes_exceeded: "This file is too large for this profile.",
  pdf_password_required: "This PDF is locked. Enter its password to continue.",
  encrypted_container: "This file is encrypted.",
  malformed_input: "This file looks damaged.",
  semantic_units_exceeded: "This file has more pages than this profile allows.",
  worker_audio_duration_exceeded:
    "This recording is longer than one hour, the most this worker accepts.",
  preview_missing: "This photo has no preview yet.",
  preview_unavailable: "This photo has no preview yet.",
};

export function ineligibleSentence(reason: string): string {
  return (
    ineligibleReasons[reason] ??
    `This profile can't process this file (${reason.replaceAll("_", " ")}).`
  );
}

export function characterLimitSentence(characters: number, limit: number): string {
  return `The text is ${characters.toLocaleString("en-US")} characters. This profile allows ${limit.toLocaleString("en-US")}.`;
}

export const conversionFailures: Record<string, { what: string; remedy: string }> = {
  retry_wait: {
    what: "Docbank hasn't finished processing this file and will keep trying. If it still isn't searchable later, check the daemon log.",
    remedy: "",
  },
  operator_required: {
    what: "Docbank couldn't finish converting this file. To try again, select the file, then Extract text. The provider may process it twice. If it still isn't converted, check the daemon log and add a re-exported copy.",
    remedy: "",
  },
  pdf_password_required: {
    what: "This PDF is locked.",
    remedy: "Select Extract text on the file and enter its password.",
  },
  provider_task_failed: {
    what: "The worker couldn't process this file.",
    remedy:
      "Check the worker's backend key and make sure Docling is running. If you change the key, restart the worker with the same job storage directory. Then select Extract text or Transcribe on the file.",
  },
  provider_authentication: {
    what: "The provider rejected the API key.",
    remedy:
      "Correct the key, then run docbank daemon restart. Then reopen the web app (run docbank web, or sign in again if you use an API key) and select Extract text or Transcribe on the file.",
  },
  unsupported_input: {
    what: "The provider doesn't accept this file type.",
    remedy: "Convert the file, then select Extract text or Transcribe on the file.",
  },
  provider_rejected: {
    what: "The provider refused this file.",
    remedy:
      "Check the provider's size and page limits, then select Extract text or Transcribe on the file.",
  },
  document_chars_exceeded: {
    what: "The text is longer than this profile's character limit.",
    remedy:
      "Raise max_document_chars (audio and video must also fit max_transcript_chars), then run docbank daemon restart. If it prints fingerprints, copy them into the rendition profile it names and repeat until it starts. Then reopen the web app (run docbank web, or sign in again if you use an API key) and select Extract text or Transcribe on the file.",
  },
};

const classWords: Record<string, string> = {
  original_file: "Original file",
  original_file_automatic: "Eligible MP4 originals throughout this vault, sent automatically",
  filename: "File name",
  derived_upload: "Preview image",
  rendition_chunk: "Extracted text",
  query_text: "Search text",
  query_and_excerpt: "Search text and excerpts",
  sanitized_markdown: "Extracted text",
  provider_markdown: "Provider text",
  normalized_evidence: "Search index",
  typed_artifacts: "Provider files",
  embedding_vector_set: "Search vectors",
  structured_evidence: "Page layout",
  provider_transcript: "Transcript",
  byte_length: "size",
  content_hash: "checksum",
  detected_media_type: "file type",
  synthetic_filename: "generic name",
  sanitized_filename: "file name",
  query_role: "search role",
};

export function describeClasses(classes: string[]): string {
  if (classes.length === 0) return "Nothing";
  const words = classes.map((item) => classWords[item] ?? item.replaceAll("_", " "));
  const text = words.join(", ");
  return text.charAt(0).toUpperCase() + text.slice(1);
}
