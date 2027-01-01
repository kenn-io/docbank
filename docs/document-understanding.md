---
last_edited: 2026-12-31
title: Document understanding in Go
description: Choose Go packages for document extraction, canonical evidence, renditions, and embeddings without opening a Docbank vault.
---

# Document understanding in Go

Use Docbank's Go packages to prepare documents for text search, OCR, or
embeddings in your own application without starting a daemon or opening a
vault. OCR extracts text from document images, and embeddings represent text or
media as numeric vectors for similarity search.

Start with the provider-neutral contracts in `document`, then choose a provider
after you decide what bytes your application may send and what results it may
retain. A rendition is a derived, readable representation of a document, and
canonical evidence is the validated text and source locations behind it.

| Your application needs to… | Package under `go.kenn.io/docbank/` |
|----------------------------|-------------------------------------|
| Validate evidence, build renditions, and prepare embedding inputs | `document` |
| Build or validate a canonical timed transcript artifact | `document/mediatranscript` |
| Identify provider destinations and define retrieval policy | `document/embedding` |
| Compare retrieval approaches | `document/embedding/eval` |
| Use a provider-neutral OCR interface or local GLM-OCR with vLLM | `document/ocr`, `document/glmocr` |
| Detect media formats and enforce input limits | `document/media` |
| Stage exact bytes for an authorized provider upload | `document/upload` |
| Bind outbound connections to a declared destination | `document/providerhttp` |
| Convert CSV locally for PDF OCR | `document/csvpdf` |
| Convert office files locally to a bounded PDF | `document/renderpdf` |
| Inspect exact physical page frames and render verified PNGs locally | `document/pagerender` |

These packages provide reusable Go contracts. For vault-owned publication,
consent, backup, and search, see
[Document processing](architecture/document-processing.md). For the daemon's
executable embedding adapters, see the
[daemon configuration](configuration.md#embedding-workers-and-credentials)
reference.

## Choose a rendition provider

Each adapter implements an extraction contract with its own limits, and the
provider descriptor and profile define the supported formats and limits rather
than a filename extension. In the table below, "Operator-hosted" means you run
the service and declare its destination, while "Hosted" means the adapter calls
an external provider. Page geometry and images stay separate from text
renditions; for the optional pinned local page runtime, see
[Verified page images](architecture/page-images.md).

| Provider package | Where it runs | Contract and scope |
|------------------|---------------|--------------------|
| `document/pdftext` | In process | PDF text-layer pages and exact `no_text_layer` omissions |
| `document/mhtml` | In process | Root page text from saved web archives and Confluence Word exports |
| `document/epub` | In process | EPUB XHTML spine text and virtual usage |
| [`document/plaintext`](https://github.com/kenn-io/docbank/tree/main/document/plaintext) | In process | UTF-8 text, including declared source, structured-text, CSV, and mail formats; one generic unit with degraded provenance |
| [`document/suppliedtranscript`](https://github.com/kenn-io/docbank/tree/main/document/suppliedtranscript) | In process | Caller-held transcript text for bounded WAV, MP3, and M4A, plus supplied SubRip captions for WAV, MP3, M4A, and MP4 originals; captions produce timed segment units with supplied provenance |
| [`document/pymupdf`](https://github.com/kenn-io/docbank/tree/main/document/pymupdf) | Local process | PDF text through a pinned, digest-verified executable |
| [`document/trafilatura`](https://github.com/kenn-io/docbank/tree/main/document/trafilatura) | Local process | Supplied HTML through a pinned isolated runner; the native runner requires Linux namespace and Landlock support |
| [`document/docling`](https://github.com/kenn-io/docbank/tree/main/document/docling) | Operator-hosted | Uploaded files through Docling Serve; structured output and Markdown |
| [`document/marker`](https://github.com/kenn-io/docbank/tree/main/document/marker) | Operator-hosted | PDF, common images, DOCX, XLSX, PPTX, EPUB, and HTML through the fixed Marker contract |
| [`document/unstructured`](https://github.com/kenn-io/docbank/tree/main/document/unstructured) | Operator-hosted | Pinned broad-format compatibility profile for the standard rendition bridge |
| [`document/tika`](https://github.com/kenn-io/docbank/tree/main/document/tika) | Operator-hosted | Pinned Apache Tika compatibility profile for the standard rendition bridge |
| [`document/datalab`](https://github.com/kenn-io/docbank/tree/main/document/datalab) | Hosted | Uploaded files through Datalab Convert |
| [`document/mistral`](https://github.com/kenn-io/docbank/tree/main/document/mistral) | Hosted | Capability-probed PDF, PPTX, optional renderpdf-backed office files, and fourteen text-family OCR formats, including the rendition-provider adapter |
| [`document/llamaparse`](https://github.com/kenn-io/docbank/tree/main/document/llamaparse) | Hosted | Resumable PDF parsing through the fixed LlamaParse v1 API |
| [`document/reducto`](https://github.com/kenn-io/docbank/tree/main/document/reducto) | Hosted | Resumable PDF and PPTX parsing through the fixed Reducto API |
| [`document/bridge`](https://github.com/kenn-io/docbank/tree/main/document/bridge) | Declared service | `docbank-rendition/v1`: submit, poll, cancel, and validate canonical source evidence |

Unstructured and Tika supply compatibility profiles for your bridge, and they
do not install those services. Local-process providers also require you to
supply the pinned runtime. If you run Trafilatura on macOS or Windows, you must
supply an audited `IsolatedRunner`.

The rendition contract accepts an `AuthorizedUpload` bound to one inspected
source, and providers cannot substitute a source URL for those bytes. Each
receipt records the source, policy, provider identity, and usage. For the
normative types and wire format, see the
[provider contract](https://github.com/kenn-io/docbank/blob/main/document/provider.go)
and [rendition bridge schema](https://github.com/kenn-io/docbank/blob/main/document/bridge/openapi.yaml).

## Convert PDF page ranges with Docling

To convert inclusive, one-based PDF pages, call `client.RenderPageRange` with a
`docling.PageRange`, such as `{First: 51, Last: 100}`. Like `Render`, each call
consumes its authorized upload, so create a fresh upload and authorization for
each range. Every call uploads the whole PDF and sends Docling Serve's
[`page_range` option](https://github.com/docling-project/docling-serve/blob/main/docs/usage.md).
Your page-range bounds must be positive and ordered, and the input must be a
PDF. Docbank doesn't count pages. Keep `Last` at or below the page count from
inspection, or the call fails.

Range results require a supported `DoclingDocument` 1.x schema, and missing or
unsupported schemas fail as malformed evidence before Markdown fallback. When
the result includes a page registry, its keys must be exactly `First..Last`.
Every nonblank text's provenance page must also fall inside the selection, even
when the registry is missing or null, while blank text is ignored. Contradictory
selections fail as malformed evidence without retry, and page units keep their
original page numbers.

Every range result carries a field omission named by
`docling.PageRangeOmissionField` (`page_range`), so you can't mistake it for
the whole document. Structured ranges report partial coverage, and any range
after page 1 also names the preceding pages as a unit omission. If structured
page evidence in a supported schema is unusable, Docbank falls back to bounded
provider Markdown with degraded provenance. Blank selections retain page units
when Markdown is empty or whitespace-only. Whole-document `Render` also permits
Markdown fallback for missing or unsupported schemas. Your application owns
range scheduling, retries, and aggregation.

## Extract PDF text locally

Use `document/pdftext` to extract PDF text in process through embedded PDFium
as `pdftext.in-process-v1`. Construct it with
`pdftext.New(pdftext.Profile{MaxDocumentBytes: 16 << 20, MaxPages: 1000})`.
In the daemon, select this provider with `docbank-pdftext-rendition/v1`; see
[configuration](usage/configuration.md#local-pdf-text-rendition).

Each page also gains the values of its filled text and choice fields, except
password and hidden fields. A page with no text layer gains them only when it
holds no image, so a scanned page under a form is still reported as omitted.
Docbank also joins words hyphenated with U+2010 at a line end, joins evenly
letter-spaced capitals, and restores the order of Arabic lam ligatures.

Each page keeps its characters and line breaks. In the Markdown it sits in a
code block. Present units keep one-based page locations, and any omission makes
the evidence partial. A page with zero native text-layer characters produces a
`no_text_layer` unit omission, while a page whose native characters extract to
empty text or only whitespace and control characters records a
`no_readable_text` omission. An entirely image-only PDF publishes its page
omissions with an empty Markdown body, zero lexical segments, and empty
navigation. Extraction removes PDFium's inferred line-wrap hyphen marker
(U+FFFE) to join wrapped words for search while leaving ordinary hyphens
intact, and strips other control characters except line feed, carriage return,
and tab. The retained Markdown keeps its frontmatter envelope even when its
body is empty. Older binaries refuse omission-only evidence or its empty
Markdown body. Use a version that supports local PDF text to read these
results.

Text-only admission accepts DCT, JBIG2, and JPX image streams without decoding
pixels and permits external references, though extraction opens no external
resource. Other adapters use default inspection, which bounds JPEG, JBIG2, and
JPX images by their headers; see
[OCR](usage/document-processing.md#ocr). Encrypted PDFs retain the
`encrypted_container` refusal. Source bytes, encoded streams,
ordinary decoded streams, page counts, text, and result bytes remain bounded.

You can set page limits from 1 through 100,000. Parser, limit, and cancellation
errors fail the build, while omissions describe absent or unreadable text.
Daemon processing authorizations expire after ten minutes, so a PDF can exceed
its processing time budget within the configured page limit. Consecutive pages
reuse one engine and open document, with a 512 MiB WASM memory cap, a 60-second
execution deadline per page, and the existing process RSS watchdog. Waiting for
the shared engine uses the job context and authorization expiry. The provider
releases the engine after about a second, or after the page in progress if that
takes longer, so a waiting redaction job can acquire it.

## Extract saved web pages locally

The daemon reads new and existing `.mhtml`, `.mht`, and `.doc` files that contain
a `multipart/related` web archive, including Confluence **Export to Word** files.
The built-in `docbank-web-page-text` profile reads archives up to 100 MiB
regardless of the stored media type. It leaves the file and type unchanged.

The daemon skips damaged archives and binary Word documents until it restarts.
It remembers up to 262,144 skipped versions. Beyond that it logs a warning
and checks additional skipped files on every pass, which can keep it busy.

You can't lower the built-in profile's limit. A separate profile that uses the
[MHTML adapter](usage/configuration.md#local-mhtml-rendition) has its own limit
and adds a second reading; the daemon still reads the file with the built-in
profile. In Go, use `mhtml.New(mhtml.Profile{MaxDocumentBytes: 16 << 20})` from
`document/mhtml`.

The reader uses the HTML or XHTML part named by
`start`, or the first HTML or XHTML part when `start` is absent. It reads
static body text, including text inside forms and saved shadow roots
(`<template shadowmode="open">` or `<template shadowmode="closed">`).
It skips other templates, controls, scripts, styles, frames, and elements
marked `hidden`. It never runs code or loads resources. CSS layout and
visibility rules do not apply.

The reader counts up from nonnegative list starts and item values. It ignores
negative numbers and the `reversed` attribute.
Inside table cells, it keeps the list text without the numbers.

In a separate profile or in Go, set the archive size limit from 1 byte through
100 MiB. With any reader, the decoded page can be up to 16 MiB or the archive
limit, whichever is lower. The reader follows
up to eight levels of MIME nesting and skips images and other resources.
Text limits count the lines and characters in the extracted page. A missing
or undecodable page, a page without readable text, a broken MIME structure,
or an exceeded limit prevents extraction.

The HTML reader counts tags, attributes, and text runs, up to 1,048,576 in
total. Marking an inline formatting element such as `<a>`, `<b>` or `<font>` as
`hidden` lowers this limit: one such element name leaves room for at most about
149,000 tags and text runs, and each additional name lowers it further.
HTML nesting is limited to 512 levels and XHTML nesting to 64.
The XHTML reader allows up to 262,144 attributes per element.

## Extract EPUB locally

Use `document/epub` to extract text in process as `epub.in-process-v1` from one
reflowable EPUB package that has XHTML spine content and no
`META-INF/encryption.xml` entry. The provider rejects encrypted content and
IDPF/Adobe font obfuscation as unsupported. Construct it with
`epub.New(epub.Profile{MaxDocumentBytes: 16 << 20, MaxUnits: 1000})`. Both
limits are required: bytes range from 1 through 500 MiB, and virtual units
range from 1 through 1,000,000. The descriptor reports `local_process` and
binds both limits to its policy identity.

To use the provider with an embedded vault, pass it through
`ProcessingProfileConfig.RenditionProvider` along with its processing profile.
In the daemon, select it with the `docbank-epub-rendition/v1` adapter; to set
the limits and find the descriptor fingerprint, see
[configuration](usage/configuration.md#local-epub-rendition). Use the public
planning and consent flow before processing.
Filename disclosure follows the profile's `disclose_filename` setting, and
extraction works with the filename disclosed or withheld.

Each declared spine occurrence produces one ordered evidence unit with its
archive path, and repeated references and `linear=no` entries count separately.
Empty entries keep their location and consume zero virtual units. Head metadata
and active XHTML content contribute no text, and images and visual layout have
limited fidelity.

Usage counts the complete normalized Markdown with LF line endings. Each line
wraps virtually at 80 Unicode code points, 48 virtual lines make one unit, and
every spine entry starts a new page. A 100-line chapter can therefore remain
one evidence unit while consuming three virtual units. Virtual wrapping leaves
retained Markdown unchanged. Configure the processing profile's retained unit
and text limits separately from the provider's virtual-unit ceiling.

The provider verifies the authorized source length and hash, applies the format
detector's ZIP limits, and rejects unsupported packages with
`unsupported_input`. Output, work, or virtual-unit overflow returns
`policy_rejected`, while a cumulative total exactly equal to `MaxUnits` is accepted.
Truncated output and partially processed books produce no successful provider
result.

## Build canonical evidence and a rendition

When an extractor can report source locations and structure, call
`NormalizeEvidenceV1` to validate `SourceEvidenceV1` and produce
`NormalizedEvidenceV1` with stable identities for ordered units, regions,
artifacts, and omissions. Locators distinguish pages, slides, sheets, records,
messages, lines, media segments, and other document units. Media segments use
half-open millisecond intervals where the start is included and the end is
excluded. Adjacent and overlapping segments are valid, and an absent time
remains absent. Completeness is reported as `complete`, `partial`, or
`degraded_provenance`. Readable text alone does not prove complete source
coverage.

Call `BuildRenditionV1` to derive sanitized Markdown, normalized units, and
lexical segments from that evidence. Lexical segments are model-independent
text spans for keyword search, while embedding chunks are built separately with
the selected model's tokenizer. Call `MarshalNormalizedEvidenceV1` to produce
the canonical retained evidence bytes and checksum.

`BuildRenditionV1` reads a unit's evidence text as Markdown. For plain text, set
`Text` to `document.LiteralMarkdown(text)`. Every character and line break is
then kept, and the unit's text and lexical segments hold the plain text. Audio
and video evidence is a transcript and is always read as plain text.

For the owning contracts, see
[evidence](https://github.com/kenn-io/docbank/blob/main/document/evidence.go),
[evidence validation and normalization](https://github.com/kenn-io/docbank/blob/main/document/evidence_codec.go),
and [renditions](https://github.com/kenn-io/docbank/blob/main/document/rendition.go).

## Normalize provider output

If you only need text normalization for ordered source units such as pages, use
`document.NormalizeDocument`. It turns those units into consistent text and
returns heading paths, chunks, checksums, and spans. Each chunk's span names a
unit (`UnitIndex`) and a character range in that unit's normalized `Text`, not
in your input. `CharStart` and `CharEnd` count Unicode characters, and `CharEnd`
is exclusive. The same input and policy always produce the same result.

```go
policy, err := document.NewNormalizePolicy(2_000_000)
if err != nil {
	return err
}

normalized, err := document.NormalizeDocument(document.SourceDocument{
	Family:   "pdf",
	UnitKind: "page",
	Units: []document.SourceUnit{
		{Index: 0, Markdown: "# Quarterly report\n\nRevenue increased."},
	},
}, policy)
if err != nil {
	return err
}
```

A policy's structural values are fixed for its normalization version, and the
only input you choose is the maximum normalized document size. Any future
change to the algorithm or structural values requires a new normalization
version, so existing checksums keep their meaning. Source family and unit-kind
identifiers must be valid UTF-8 without control characters so they remain
stable in fingerprints and provider-facing locators. Version 3 binds truncation
into unit, chunk, and document checksums. A complete shorter document therefore
cannot share an identity with a longer document whose retained evidence or
remaining units were truncated by a normalization bound.

## Build evidence from a supplied transcript

If your application already has transcript text, you can pass it through the
same evidence and rendition contracts as other document families:

```go
evidencePolicy, err := document.NewEvidencePolicy(100_000)
if err != nil {
	return err
}
evidence, artifact, err := document.BuildTranscriptEvidenceV1(
	document.SuppliedTranscript{Provider: "beeper", Text: transcript}, evidencePolicy,
)
if err != nil {
	return err
}
_ = artifact // retain the provider transcript with the source record
```

By default, the daemon accepts supported audio originals up to 4 GiB, and
upload, staging, hashing, inspection, publication, and sealed provider spooling
all use bounded buffers. The built-in supplied-transcript and supplied-captions
profiles accept these originals without loading the audio into memory, while
their transcript and response limits remain 16 MiB. To set a smaller source
ceiling, configure
[`[media].max_source_bytes`](configuration.md#audio-and-video-transcription), or
set `ProcessingOptions.MediaMaxBytes` for an embedded vault. Smaller caller
inspection and profile policies still apply, hosted transcription providers
keep their own input limits, and audio duration remains limited to 24 hours.

Use a lowercase identifier for the provider. The `supplied-transcript/v1` JSON
artifact keeps the exact provider name and transcript text, while normalized
evidence and the rendition still apply their Unicode, Markdown, and character
limits.

The evidence uses the `audio` family, a generic unit, and
`degraded_provenance` completeness. Supplied text has no timing or speaker
information, and your application must associate it with the audio source and
source version. This function does not inspect audio, run speech recognition,
verify the provider's identity, or create ingestion and search records.

If you want the same transcript to travel through the rendition contract,
sealed upload, authorization, receipt, and retained artifact, construct a
`document/suppliedtranscript` provider whose `Source` uses the sealed audio
digest as its key. The provider identity includes your source binding. Use a
different binding for each transcript source to give it a distinct descriptor.
Docbank cannot verify that the binding identifies the `Source` implementation
or the transcripts it returns.

The audio capability path also accepts M4A originals with `.m4a` and
`audio/mp4`, with `audio/x-m4a` as an alias. While streaming the original, it
verifies sound-only AAC/ALAC track metadata, local sample ranges, and finite
duration, and the local transcript and caption providers can use that
capability without decoding audio. For container requirements and byte
ceilings, see [media recordings](cli-reference.md#docbank-media). The opt-in
Docling ASR v2 adapter submits those original bytes for speech recognition
through the existing consent-bound rendition worker. Its separate descriptor
preserves the v1 WAV/MP3 consent boundary. See
[audio and video transcription configuration](configuration.md#audio-and-video-transcription)
for service and decoder requirements. Gemini audio qualification remains
limited to WAV and MP3.

The opt-in Docling ASR v3 contract adds support for `video/mp4` files with a
`.mp4` extension. Its sealed `video_audio_track` inspection policy streams the
original file to verify that it has exactly one qualified AAC/ALAC sound track
(refusing movies with more than one sound track) and local sound-sample ranges,
while admitting non-visual metadata and timecode tracks. It keeps the 16 MiB
movie-metadata bound and 1 GiB source ceiling while avoiding the visual 20 MiB
and 10,000-frame limits. It rejects fragmented containers, videos without
qualified sound, and sound tracks whose edit list would shift transcript times:
an empty edit, several edits, or a media start beyond ordinary AAC encoder
priming.

Existing inspection policies omit the `video_audio_track` flag, preserving
their bytes and checksums, and supplied captions keep visual inspection. On the
provider host, FFmpeg demuxes the audio. Timed text becomes video-family
transcript evidence, and embedded frame images remain subject to the existing
response bound.

The v4 contract adds a separate sealed `quicktime_audio_track` policy for
`video/quicktime` files whose provider filename ends in `.mov` (`document.mov`
when the name is withheld). It requires the QuickTime major brand, a picture
track, qualified AAC configuration, local sound ranges, and one-frame AAC
packet timing, and it applies the same sound-timeline refusal as v3. After v4
consent, the provider receives the original bytes and returns timed video
transcript evidence. Supplied captions and existing ASR profiles keep their
prior inspection policies.

When the source supplies segment timing, use `document/mediatranscript`. Its
`media-transcript/v1` artifact retains ordered text, start and end
milliseconds, and an optional speaker for each segment. `ParseSubRip` accepts
the bounded `subrip/v1` grammar, keeps styling tags verbatim, and infers
nothing about language, speakers, or timing. `Build` converts that artifact
into audio or video source evidence and a retained transcript artifact. Segment
starts must not regress, while adjacent and overlapping cues remain distinct.
Speaker text participates in evidence identity when present, and omitting it
keeps the supplied form free of invented values.

### Supplied caption timing limits

When a cue starts before the recording ends but finishes after it, the
`supplied-captions` profile ends that cue at the recording's measured duration
in the transcript. All other cue times stay as supplied, and the imported
caption file is unchanged. If any cue starts at or after the end of the
recording, the profile rejects the entire caption file. Check that the captions
match that recording before you import them.

## Run Mistral OCR safely

Docbank refuses Mistral uploads until you supply a validated capability
manifest for the configured endpoint, model, and policy. A capability manifest
records what a live provider probe demonstrated. Docbank supplies no live
manifest, and provider documentation alone does not authorize uploads.

To prepare that evidence:

1. Call `WriteProbeFixtures` to create synthetic test documents.
2. Call `ValidateProbeFixtures` locally, without credentials or HTTP.
3. Create `NewClient(API key)` and call `RunCapabilityProbe`.
4. Review and retain the resulting `CapabilityManifest`.

Fixture generation creates the candidate formats deterministically, while five
legacy formats require operator-supplied synthetic seeds named `doc`, `ppt`,
`xls`, `numbers`, and `msg`. Fixture and staging directories must be private.
The authenticated probe authorizes PDF through a provider-request bound, and it
can authorize PPTX when its local slide count matches the provider's processed
units. After provider acceptance, it records primary-fixture evidence for TXT,
Markdown, CSV, JSON, JSONL, YAML, Go, Python, JavaScript, RST, LaTeX, XML, EML,
and MSG. Native XLSX remains unauthorized through the capability probe, even
when extraction succeeds during a probe. Configured render policies use the PDF
authority for XLSX instead.

Text formats use `provider_response` enforcement rather than counting lines,
records, or messages as pages. Docbank checks that Mistral returns at least one
page, that the number of returned pages equals `pages_processed`, and that both
stay within `MaxUnits`. A CSV with more than 5,000 rows can therefore be
submitted when it fits the input byte limits.

Before upload, `MaxDocumentBytes` limits every file, and text detection rejects
text inputs above 50 MiB. These byte limits do not establish a provider page or
spending limit, and Mistral may process and charge for a document before
Docbank rejects an over-limit response. If your application requires a
pre-upload page or spending bound, do not authorize text formats through this
route.

Capability manifests use schema v4, and existing v3 manifests are rejected for
all formats, including PDF and PPTX. Rerun the authenticated capability probe
and replace the manifest before processing documents. If validation reports
that a registered format "does not explain its unverified bound", rerun the
probe as well, and review application consent against the resulting policy
fingerprint.

A release that changes the pinned model rejects manifests recorded for the old
model, so rerun the probe and review consent. If every result returns
`invalid_model`, Mistral no longer serves the pinned model.

DOCX, DOC, ODT, RTF, PPT, XLS, ODS, and XLSX share one production route. Set
`PolicyConfig.RenderPDF` to a validated `renderpdf.Policy` and supply PDF
capability evidence in the same manifest. `Policy.Authorize` keeps the original
format identity while granting a local-exact bound for the render route. Native
office probe results remain diagnostic observations and do not authorize native
office bytes.

For each production document:

1. Call `Policy.Authorize(validated manifest, declared format)`.
2. Check your application's consent record against `PolicyFingerprint`.
3. Call `Prepare` with private staging storage, or `PrepareMemory` to avoid
   staging files for direct uploads. Formats rendered to PDF still use the
   renderer's temporary files.
4. Call `Process`. The detected format must match the authorization.
5. Call `Release` on success or failure.
6. Call `NormalizeDocument(Result.Document, Policy.NormalizePolicy())` on a
   successful result.

`Prepare` copies one input into a private, bounded, immutable staging file and
verifies your `ExpectedSize` and `ExpectedSHA256`. `PrepareMemory` keeps a copy
in memory, computes its size and SHA-256, and zeroes that copy when you call
`Release`. If you use `PrepareMemory` and expect a known hash, compare
`SHA256()` yourself. For direct formats, `Process` reopens and verifies staging
files on every attempt, or clones the private memory copy without re-hashing
it. It derives request options from the policy and authorization, bounds the
response, and converts validated provider output into `document.SourceDocument`.
For a configured render profile, it calls `renderpdf.Convert` once, counts the
generated PDF, checks `MaxUnits`, `MaxPages`, `MaxPDFBytes`, and
`MaxDocumentBytes` before HTTP, and uploads that PDF on every retry. The
returned document keeps the original family and page unit kind, and its result
carries both the original and generated PDF hashes. Call `Release` on every
success or failure path.

To display a local preparation failure, follow
[Show preparation failures](#show-preparation-failures), and keep the original
error for retry and cancellation decisions.

The rendition adapter verifies source identity before submission. For PDFs, it
compares the returned page count with that inspected count. For PPTX, it counts
the listed PresentationML slides, rejects invalid slide references or
over-limit decks before upload, and compares the provider's processed count
with that local count. Configured office formats use the shared render route.
Rendered Word keeps complete page evidence, while rendered presentations and
spreadsheets use one generic degraded evidence unit with an omission because
PDF pages do not identify the original units. The receipt records the generated
PDF hash and input bytes, and text formats use the response checks described
above. For the source and result checks, see
[Mistral rendition processing](https://github.com/kenn-io/docbank/blob/main/document/mistral/rendition.go).

The PPTX count always includes hidden slides. That count assumes Mistral
processes every listed slide. The probe fixture contains one visible slide and
does not verify hidden-slide behavior. If Mistral skips hidden slides, the
count comparison fails after upload and may incur provider charges.

Native XLSX production uploads remain blocked because its native provider
authority is unverified. With `PolicyConfig.RenderPDF`, XLSX follows the render
route and Mistral enforces the generated PDF page count before upload. The
returned processor result keeps the original family and page unit kind, and
rendition evidence for rendered presentations and spreadsheets uses generic
degraded provenance.

Your application remains responsible for credentials, human consent, spending
and scheduling limits, durable manifests, job orchestration, persistence, and
search serving. Those application decisions stay outside the reusable packages
and their policy identity.

## Prepare text for semantic retrieval

Use `document.BuildEmbeddingInputs` to convert canonical normalized evidence
into a sealed generation of provider-ready document inputs. It never reads the
retained Markdown, so YAML frontmatter, checksums, build identifiers, and
navigation metadata cannot enter embedding text.

The processing profile's `EmbeddingChunkPolicyV1` declares how to build chunks.
It records the tokenizer name and revision, content token budget, overlap,
formatter, truncation policy, and attachment-context rules. A tokenizer
determines the token units that the model counts.

`document.NewInputPolicy` combines that declaration with:

- A `document.Tokenizer` implementation reporting the declared identity.
- The binding's fixed model-input contract.
- The lexical evidence fingerprint, which identifies the text evidence.
- The provider's hard token and byte limits for the complete rendered input.

The resulting policy belongs to one rendition-chunk binding.

```go
policy, err := document.NewInputPolicy(binding, tokenizer, lexicalFingerprint, nil)
if err != nil {
	return err
}

generation, err := document.BuildEmbeddingInputs(evidence, policy, document.GenerationLimits{
	MaxInputs:              10_000,
	MaxTotalContentTokens:  4_000_000,
	MaxTotalRenderedTokens: 5_000_000,
	MaxTotalContentBytes:   64 << 20,
	MaxTotalRenderedBytes:  80 << 20,
	MaxFittingWorkTokens:   50_000_000,
	MaxFittingWorkBytes:    1 << 30,
})
if err != nil {
	return err
}
```

Chunking prefers page, heading, region, and table boundaries before splitting
by tokens. The configured token budget applies to content only. Docbank renders
the document role envelope and any declared attachment context on top of that
content, then recounts the complete rendered input against the provider limits.
Overlap is measured in emitted tokens, and every input keeps its heading path
and the source span it came from.

Generation limits can reject a build, and they cannot change its output or
enter the fingerprints. All other policy values enter the generation's policy
fingerprint. If you declare `AttachmentContextSnapshot`, it also binds the
attachment titles and context to the generation's identity.

Use `MarshalEmbeddingInputGeneration` to produce the canonical byte form.
`DecodeEmbeddingInputGeneration` accepts only that form under the limits you
supply, rejecting forged totals, policy fingerprints, and checksums.
`ToEmbeddingInputs` accepts only the model-input contract used to build the
generation.

`EgressIdentity` gives you separate endpoint-sensitive fingerprints for
document embedding and query embedding, without including credentials.
`VectorSpaceIdentity` separately pins provider, model revision, dimension, and
normalization without an endpoint, so your application can reuse compatible
vectors while still requiring fresh consent when their destination changes.

The shared retrieval helpers default omitted and `auto` search to lexical mode,
so no query goes to an embedding provider unless you select `semantic` or
`hybrid` mode. Candidate limits default to 100 and cannot exceed 1,000.
`CollectScopedCandidates` requires the backend to apply scope before its vector
cutoff and pages until authoritative exhaustion or a `limit+1` overflow probe.
Reciprocal-rank fusion preserves lexical and semantic signals and reports
overflow from either input lane or the fused union.

Use `document/embedding/eval` to run versioned public or synthetic corpora
through repeatable retrieval systems. Reports include Recall@5/10/20, nDCG@10,
MRR, hit@1, hit@10, critical misses, provider calls and input/output usage,
query latency, token evidence, and cost evidence. You can add an optional
reranker over a top-N prefix; ties keep their retrieval order and the remaining
results stay in place. Repeated trials retain query observations and report
empirical minimum, mean, maximum, and nearest-rank p95 values. The developer
comparison runs against a temporary real Docbank store and the existing
lexical, vector-index, and fusion owners, using synthetic documents only as
test data. Offline provider rows and synthetic vector rows validate wiring
only, so they do not support a quality recommendation. Missing provider runs or
usage evidence remain unavailable, skipped rerank calls add no usage or pricing
basis, and cost totals use only observations from stages that ran. Keep raw as
the default until measured results justify a different recipe.

To run the live comparison, set `COHERE_API_KEY` and `TYPESAFE_API_KEY`, then
run `RERANK_EVAL_LIVE=1 go test -tags fts5 ./scripts/rerank-eval -run
'^TestLiveRerankComparison$' -count=1 -v` from the repository root. Ordinary
tests compile the live adapter setup and check pricing inputs without making
live calls. To include costs, also set `RERANK_PRICING_DATE` (`YYYY-MM-DD`),
`TYPESAFE_MICROS_PER_TOKEN`, and `COHERE_MICROS_PER_SEARCH_UNIT` together.

## Choose an embedding provider

The adapters below implement `document.EmbeddingProvider`, and their
descriptors pin the model-input contract, input kind, vector dimensions, and
compatibility identity. A provider package is not a daemon configuration
option. Your application must supply matching profiles, authorization, and
named credential resolution.

| Provider package | Contract and scope |
|------------------|--------------------|
| [`document/openaicompat`](https://github.com/kenn-io/docbank/tree/main/document/openaicompat) | Explicit operator-hosted OpenAI-compatible text embeddings; deployment identity is required |
| [`document/openai`](https://github.com/kenn-io/docbank/tree/main/document/openai) | Fixed hosted `text-embedding-3-large` contract; separate from the operator-hosted adapter |
| [`document/mistral`](https://github.com/kenn-io/docbank/blob/main/document/mistral/embedding.go) | Hosted `mistral-embed` text embeddings |
| [`document/voyage`](https://github.com/kenn-io/docbank/blob/main/document/voyage/embedding.go) | Hosted Voyage 3.5/4 text, `voyage-context-4`, and capability-authorized direct-file embeddings |
| [`document/cohere`](https://github.com/kenn-io/docbank/tree/main/document/cohere) | Hosted `embed-v4.0` text and inspected-image inputs; distinct document and query roles |
| [`document/gemini`](https://github.com/kenn-io/docbank/tree/main/document/gemini) | Hosted `gemini-embedding-2` text and authorized image, audio, video, and PDF files |
| [`document/zeroentropy`](https://github.com/kenn-io/docbank/tree/main/document/zeroentropy) | Hosted `zembed-1` text with explicit output encoding, latency policy, and dimensions |
| [`document/embeddingbridge`](https://github.com/kenn-io/docbank/tree/main/document/embeddingbridge) | Synchronous `docbank-embedding/v1` transport for text and authorized original files, plus `v2` for image inputs |

`openaicompat.BGEM3Profile` and `openaicompat.Qwen3Profile` build reviewed
self-hosted profiles. BGE-M3 uses one dense 1,024-dimensional vector, while
Qwen3 supports its 0.6B, 4B, and 8B models at their native dimensions and
requires a query instruction. Both pin weights and tokenizer revisions,
pooling, and sequence limits, and both exclude sparse and multi-vector outputs.
For details, see the
[deployment contracts](https://github.com/kenn-io/docbank/blob/main/document/openaicompat/profiles.go).

The existing custom text contract also supports an optional
[EmbeddingGemma 2 native-768 recipe](configuration.md#optional-embeddinggemma-2-text-recipe).
Its configuration and synthetic transport checks do not qualify a live model
deployment, and you supply the server and its immutable recipe.

Voyage text profiles can embed retained rendition chunks and serve text queries
when you supply `EmbeddingProfile.DeploymentEpoch`, set the descriptor's
`ModelRevision` to that epoch, and enable `SupportsTextQuery`. The native
adapter sends document and query roles, pins dimensions, and requests float
vectors without `encoding_format`. It accepts and discards the optional string
`text` response item member, while all other unknown members still fail
decoding. Other providers keep their existing strict schemas. Finite, nonzero
vectors must match the pinned dimension. Retrieval profiles require cosine
distance and unit-length vectors whose squared norm differs from one by at most
`1e-4`, and the adapter never silently normalizes provider drift. For supported
models and your epoch responsibilities, see
[Voyage text runtime configuration](configuration.md#voyage-text-retrieval).

Voyage contextual requests contain one document's ordered chunks. Unpinned
Voyage profiles and Mistral's mutable hosted aliases remain export-only and do
not advertise a serving-time text query encoder. Do not infer query
compatibility from an equal vector dimension.

Gemini's profile selects either inline bytes or the Files API, and direct-file
requests need matching inspected capability and disclosure fingerprints. The
Files API path includes bounded polling and cleanup, and its policy identity
records the provider retention ceiling. The direct-file adapter accepts
PNG/JPEG images, WAV/MP3 audio up to three minutes, MP4/QuickTime video up to
two minutes, and PDFs up to six pages, subject to matching inspection bounds.
The
[Gemini contract](https://github.com/kenn-io/docbank/blob/main/document/gemini/profile.go)
separates that provider retention from Docbank's local derivative retention.

The standard embedding bridge sends a canonical manifest before any file parts
and validates the synchronous response against the input identities. Version 1
handles text and authorized original files, and version 2 handles image
previews. Its
[OpenAPI contract](https://github.com/kenn-io/docbank/blob/main/document/embeddingbridge/openapi.yaml)
and JSON schemas own the wire limits.

## Detect and bound visual attachments

Use `media.Detect` to identify JPEG, PNG, WebP, GIF, and MP4 from their bytes.
It does not trust the declared media type or decode pixels and samples; instead,
it reads the metadata needed to enforce input limits:

- Dimensions, including every declared axis bound for MP4 and every GIF frame
  within the logical screen.
- Verified frame counts, including animated WebP and APNG.
- MP4 duration, using the longest movie, track, media, or sample-timing value.

MP4 video tracks must contain out-of-band H.264 (`avc1`/`avcC`) or H.265
(`hvc1`/`hvcC`) dimensions, plus `mdhd` and `stts` timing. The detector rejects
in-band or missing evidence as malformed and does not substitute a smaller
container summary.

`media.Evaluate` checks byte, pixel, frame, and duration caps along with the
policy's still-image, animation, and video settings, returning stable reasons
such as `too_many_pixels` or `animated_not_allowed`. If the policy caps
duration, it refuses video with an unmeasurable duration.

```go
metadata, reason, err := media.Inspect(reader, size, "image/png", media.DefaultPolicy())
if err != nil {
	return err
}
if reason != media.ReasonEligible {
	return recordIneligible(reason)
}
```

This package has no notion of attachment ownership, roles, or hashes; handle
those as application pre-filters.

## Embed images and video with Voyage

Voyage uploads fail closed until you produce and supply a validated capability
manifest for the pinned endpoint, model, and dimension. Docbank ships no live
manifest. Each capability is authorized separately: JPEG, PNG, WebP, still GIF,
animated GIF, and MP4 documents; text queries; JPEG, PNG, WebP, and still GIF
image queries; text-then-PNG queries; text-then-media documents probed per
format; and mixed-format batches at the policy limit. Recorded probe evidence
decides whether animated GIF, video, or a given query shape may be sent.

To prepare a manifest:

1. Call `WriteProbeFixtures` to generate JPEG, PNG, and GIF fixtures and copy
   operator-supplied WebP and MP4 seeds.
2. Call `ValidateProbeFixtures` locally, without credentials or HTTP.
3. Create `NewClient(API key)` and call `RunCapabilityProbe`.
4. Review and retain the resulting `CapabilityManifest`.

Because the Go standard library cannot encode WebP or MP4, you supply synthetic
seeds named `image_webp.webp` and `video_mp4.mp4`. You also supply
`image_webp_alt.webp` and `video_mp4_alt.mp4`, which are variants of the same
formats with different content, so that pixel contribution is demonstrated
within each format. The seed directory, destination parent, and published fixture directory
must be owner-private. Fixture generation publishes a complete new directory
atomically instead of updating an existing one. The probe stores no media,
vectors, or responses, and the manifest records only sanitized pass, reject,
and fail observations.

For each production item:

1. Call `Policy.AuthorizeAll(validated manifest)`.
2. Check your application's consent record against `PolicyFingerprint`.
3. Call `media.Inspect` and require the item to be eligible under the policy.
4. Call `Client.EmbedDocuments(inputs, authorizations)`.

`EmbedDocuments` accepts only the probed input shapes `[media]` and
`[text, media]`. Before allocating a request, it enforces item and byte limits,
and it also:

- Detects every media part again and serializes from the detected metadata.
- Requires authorization for each part's format and animation state.
- Requires that format's interleaved capability for `[text, media]`.
- Requires the batch capability for more than one input.

`EmbedQuery` accepts `[text]`, `[image]`, or `[text, image]`, and each shape
needs its own probed capability. Image authorization is per format, and
combined text and image queries support PNG only.

Every response vector must have a unique index and the exact dimension. The
client does not follow redirects, and provider response bodies do not appear in
errors. Use `IsRetryable`, `RetryAfter`, and `MetricsFromError` when scheduling
retries.

Your application remains responsible for credentials, human consent, spending
and scheduling limits, durable manifests, job orchestration, vector storage,
and search serving. Importing this library does not enable a vault workflow.
For the daemon's separate retained-job requirements, see
[Configuration](configuration.md#embedding-workers-and-credentials).

## Convert CSV locally for PDF OCR

Use `document/csvpdf` to convert a declared `text/csv` source into a PDF for
the existing PDF OCR path. Conversion runs locally and never uploads content or
looks up credentials.

Before returning a result, the converter verifies the source byte count and
SHA-256, parses records, labels each cell, and counts PDF pages. It closes
`ocr.Source.Content` on every success and failure path.

```go
policy, err := csvpdf.NewPolicy(csvpdf.DefaultLimits())
if err != nil {
    return err
}
converted, err := csvpdf.Convert(ctx, originalCSV, policy)
if err != nil {
    return err
}
receipt := converted.Receipt()
pdfSource, err := converted.Source()
if err != nil {
    return err
}
// Keep the receipt with pdfSource before a later caller authorizes upload.
```

If conversion fails, follow [Show preparation failures](#show-preparation-failures)
to choose a display message.

The defaults are also hard ceilings, and `NewPolicy` accepts positive, tighter
limits.

| Limit | Maximum |
|-------|---------|
| Source bytes | 1 MiB |
| PDF bytes | 10 MiB |
| Records | 10,000 |
| Cells | 50,000 |
| Bytes per cell | 64 KiB |
| Generated pages | 100 |

The embedded Go Mono font covers a subset of Latin, Greek, Cyrillic, and common
punctuation or symbols. Conversion rejects missing glyphs, characters outside
the Unicode basic multilingual plane, combining marks, shaping scripts,
formatting controls, and control characters other than cell newlines. Use
precomposed accented characters such as `é`.

CSV quoting, blank lines, and CRLF normalization follow Go's `encoding/csv`.
The output preserves empty cells, variable-width records, and quoted newlines,
with long cells continuing onto later pages and formulas kept as literal text.

Keep the receipt with the source. It records the original and generated hashes
and byte counts, converter version, policy fingerprint, and mapping from
generated pages to original records and cells. Span identifiers start at one,
and a record may span several pages. To cite a CSV cell from PDF OCR output,
use this mapping to translate the generated page reference.

The receipt does not authorize upload. Before uploading, your application must:

1. Verify the PDF capability manifest and consent.
2. Choose PDF byte and page limits large enough for the conversion.
3. Retain the conversion policy with that consent.

This Go API does not add CSV OCR to the daemon or CLI.

## Show preparation failures

`mistral.Prepare`, `mistral.PrepareMemory`, and `csvpdf.Convert` attach
`ocr.PreparationError` to local source and conversion failures. Extract it with
`errors.AsType[*ocr.PreparationError]` and display its `Error()` value, which
contains fixed text. The original cause remains available through `Unwrap()`
for private diagnostics.

Never display the original `err.Error()` or an unwrapped cause. Even when an
error contains a `PreparationError`, the full error may include joined cleanup
errors with filesystem paths or parser details. If no `PreparationError` is
present, display a fixed fallback message.

Check cancellation and deadlines first. A canceled operation may also contain
a description for a source-close failure:

```go
func preparationMessage(err error) string {
    switch {
    case errors.Is(err, context.Canceled):
        return "Document preparation canceled"
    case errors.Is(err, context.DeadlineExceeded):
        return "Document preparation timed out"
    }
    if description, ok := errors.AsType[*ocr.PreparationError](err); ok {
        return description.Error()
    }
    return "Document preparation failed"
}
```

Use the original error for scheduling decisions rather than matching display
descriptions. For `ocr.Processor` failures, call `ocr.ErrorKindOf(err)`. For
direct `mistral.Prepare` calls, check `errors.Is` against
`mistral.ErrSpoolCapacity`, `mistral.ErrSpoolUnavailable`, and
`mistral.ErrInvalidSource`. `mistral.PrepareMemory` returns
`mistral.ErrInvalidSource` for invalid content and never returns spool errors.
In all of these paths, and for `csvpdf.Convert`, use `errors.Is` for context
errors. Display descriptions are not retry classifications. Do not match their
text to decide whether to retry.

## Convert office files locally to PDF

Use `document/renderpdf` when your application needs a local PDF derived from
DOCX, DOC, ODT, RTF, PPT, XLS, ODS, or XLSX. Using an operator-pinned
LibreOffice executable, the converter first writes FODT, FODP, or FODS inside
the Linux sandbox, checks the normalized XML for external or active content,
and then renders only admitted bytes to PDF.

### Set up the renderer

The built-in runner targets Linux on amd64 and arm64. It requires user, mount,
PID, network, and IPC namespaces, seccomp filters, and Landlock filesystem ABI 3
or newer, and your application must be allowed to create those namespaces. On
Ubuntu, AppArmor may block unprivileged user namespaces. Your AppArmor policy
must allow the launcher to create them. Container policy must also permit the
required namespaces. If the required isolation cannot be installed, conversion
fails. On macOS and Windows, you must supply an audited `renderpdf.Runner`.

On Debian or Ubuntu, install LibreOffice Writer and record the approved
executable's SHA-256 during operator setup:

```bash
sudo apt-get update
sudo apt-get install --no-install-recommends -y libreoffice-writer libreoffice-impress libreoffice-calc
sha256sum /usr/lib/libreoffice/program/soffice.bin
```

`DefaultRuntimeRoots` selects Debian/Ubuntu paths for amd64 and arm64,
including LibreOffice, its libraries, and fonts, while other layouts need an
explicit list of runtime roots. Discover and retain the manifest during
operator setup, then build a policy from its files, symlinks, and identity,
passing the approved executable digest as `executableSHA256`:

```go
package renderer

import "go.kenn.io/docbank/document/renderpdf"

func newOfficeRenderPolicy(executableSHA256 string) (renderpdf.Policy, error) {
    manifest, err := renderpdf.DiscoverRuntime(renderpdf.DefaultRuntimeRoots())
    if err != nil {
        return renderpdf.Policy{}, err
    }
    return renderpdf.NewPolicy(renderpdf.Renderer{
        Executable:       "/usr/lib/libreoffice/program/soffice.bin",
        ExecutableSHA256: executableSHA256,
        Runtime:          manifest.Files,
        RuntimeSymlinks:  manifest.Symlinks,
        RuntimeIdentity:  manifest.Identity,
    }, renderpdf.DefaultLimits())
}
```

Keep the policy for subsequent conversions. Changed runtime bytes or a changed
executable fail verification. After a LibreOffice, library, or font update,
approve the updated installation and rebuild the policy. Do not rediscover the
runtime or replace the approved digest for each input document.

### Convert a source

```go
converted, err := renderpdf.Convert(ctx, source, "docx", policy)
if err != nil {
    return err
}
receipt := converted.Receipt()
pdfSource, err := converted.Source()
if err != nil {
    return err
}
// Keep receipt with pdfSource before a later caller authorizes upload.
```

The DOCX, DOC, ODT, and RTF profiles emit FODT, PPT emits FODP, and XLS, ODS,
and XLSX emit FODS. Ordinary web and email links on text or shapes can pass
when they require a click. Local formulas, fragment links, and embedded
raster images remain valid.

If `errors.Is(err, renderpdf.ErrOfficeExternalReference)` is true, ask the
user whether to convert this file with its linked images or hyperlinks.
After approval, call `policy.WithOfficeExternalReferences(source.SHA256)`
and retry `Convert` with the returned policy and a fresh source reader.
The exception applies only to those exact bytes. The sandbox still blocks
network access, so linked images may be missing from the PDF.

The scanner rejects XML Base, scripts, event handlers, DDE, external
formulas, database sources, charts, OLE, plugins, and nested documents.
It accepts empty Basic script metadata, presentation layout placeholders,
and local spreadsheet filter and sort ranges. The render policy limits normalized bytes,
PDF bytes, work bytes, XML depth and elements, and generated PDF pages.
`MaxPages` sets the limit for generated PDF pages.

Each XML character-data token, including base64 image data, is limited to
1 MiB. A document within the overall byte limit can still exceed this limit
when it contains a large embedded image.

The receipt records both source and normalized identities, the PDF hash, the
page count, the policy, and the runtime identities. `Result.Source` is a fresh
`application/pdf` source, and the receipt does not authorize upload. The
Mistral adapter reuses this receipt for its configured office route, which
remains Go-only. The daemon runs the PDF rendition route through a configured
[Mistral OCR profile](configuration.md#document-ocr-with-mistral), while native
office authority remains separate when the render policy is absent.

## Package boundary

Dependencies run in one direction:

```text
application storage and workers
  -> document/mistral (optional provider transport)
  -> document (provider-neutral normalization)

application storage and workers
  -> document/voyage (optional provider transport)
  -> document/media (provider-neutral detection and eligibility)

application storage and workers
  -> document/embedding (provider-neutral text planning and retrieval contracts)
  -> document (provider-neutral normalization)
```

No public package imports Docbank's vault, database, daemon, or queue. Local
extractors can use `document` without depending on Mistral or any network
transport. You can use `document/embedding` without a database or provider
client, and you can use `document/media` alone to record image dimensions at
ingest without any provider.

## Read a single image on a laptop or small GPU

For a PNG or JPEG, use [Kit’s `embedclient.ReadImage`](https://pkg.go.dev/go.kenn.io/kit/embedclient#ReadImage) from Kit v0.75.0 or later.
First, call [`embedlocal.Install`](https://pkg.go.dev/go.kenn.io/kit/embedlocal#Install) with `Model: embedlocal.OCRModel`, the `DataDir` from `embedlocal.DefaultDir()`, and a `Confirm` callback that approves the download.
Then pass the returned `DataDir` and `Executable` with the same `Model` to [`embedlocal.Endpoint`](https://pkg.go.dev/go.kenn.io/kit/embedlocal#Endpoint), which starts the local GLM-OCR server if it isn't running.
See [Kit's install guide](https://github.com/kenn-io/kit/blob/v0.75.0/docs/kennembed.md#reading-an-image) for download size and image limits.

Pass the returned `/v1` URL and the image bytes to `embedclient.ReadImage(ctx, baseURL, image)`.
Convert WebP images to PNG or JPEG first.

For PDF page layout, use Docbank’s `document/glmocr` client with the [vLLM service](https://github.com/kenn-io/docbank/tree/main/deploy/glmocr).
The service requires a larger NVIDIA GPU.
