---
last_edited: 2026-12-31
title: Document processing configuration
description: Configure processing profiles the daemon can run, with credentials kept outside the portable policy.
---

# Document processing configuration

You configure document processing in `$DOCBANK_HOME/config.toml`, and the daemon
reads the file when it starts. Restart the daemon after you change the
configuration.

Provider endpoints, secret values, environment-variable mappings, filesystem
paths, and transport-only runtime controls stay local to your deployment. They
do not enter portable metadata or backups. The non-secret `credential:<name>`
reference and the selected document, response, unit, batch, and input limits
become part of the canonical `ProcessingProfileV1`, so Docbank keeps them with
the profile and derivative records.

A processing setup connects four named layers:

- `[rendition_profiles.<name>]` binds a rendition adapter, its descriptor,
  document, response, and unit limits, requested artifact roles, disclosure
  settings, and a trust boundary. The daemon's local adapters are
  `docbank-plaintext-rendition/v1`, `docbank-epub-rendition/v1`,
  `docbank-mhtml-rendition/v1`, and
  `docbank-pdftext-rendition/v1`. Each must agree with the configured descriptor
  and `local_process` trust boundary.
- `[embedding_profiles.<name>]` binds an embedding descriptor, input kind,
  optional rendition-chunk tokenizer and limits, and an optional pinned hosted
  runtime. Its trust boundary, descriptor, disclosure fingerprint, and model
  input contract become part of the portable profile identity.
- `[retrieval_profiles.<name>]` sets finite lexical and vector candidate
  limits.
- `[processing_profiles.<name>]` selects an optional rendition profile, zero or
  more embedding profiles, one retrieval profile, normalization and retention
  fingerprints, and whether Docbank retains sanitized Markdown, provider
  Markdown, or typed artifacts.

At startup, the daemon rejects empty processing profiles, duplicate embedding
bindings, and references to layers that do not exist. A profile without a
rendition cannot retain rendition Markdown. After you restart the daemon, run
`docbank processing profiles` to see which profiles can run. A configured name
is not usable until every selected adapter, descriptor, and required tokenizer
agrees with its portable contract.

## Local EPUB rendition

To extract EPUB files locally, use `docbank-epub-rendition/v1` with descriptor
ID `epub.in-process-v1`. Set `max_document_bytes` from 1 through 524288000 and
`max_units` from 1 through 1000000. Filename disclosure follows
`disclose_filename`. For supported packages and virtual-unit counting, see
[local EPUB extraction](../document-understanding.md#extract-epub-locally).

To add the profile and find its `descriptor_fingerprint`:

1. Add this block to `config.toml` and set your limits. Every field except
   `disclose_filename` is required. The zeroes are a placeholder that step 3
   replaces. The other repeated-digit fingerprints are placeholders for your
   policy identities. Local extractors use no credential, so `credential:none`
   needs no `[credential_bindings]` entry.

    ```toml
    [rendition_profiles.epub]
    adapter_contract = "docbank-epub-rendition/v1"
    descriptor_id = "epub.in-process-v1"
    descriptor_fingerprint = "0000000000000000000000000000000000000000000000000000000000000000"
    authorization_fingerprint = "1111111111111111111111111111111111111111111111111111111111111111"
    deployment_fingerprint = "2222222222222222222222222222222222222222222222222222222222222222"
    disclosure_fingerprint = "3333333333333333333333333333333333333333333333333333333333333333"
    upload_options_fingerprint = "4444444444444444444444444444444444444444444444444444444444444444"
    credential_binding = "credential:none"
    trust_boundary = "local_process"
    disclose_filename = false
    requested_artifacts = ["structured_evidence"]
    max_document_bytes = 16777216
    max_response_bytes = 16777216
    max_units = 1000
    ```

2. Run `docbank daemon restart`. The daemon refuses to start and reports the
   expected value. Docbank stays unavailable until you finish step 3.
3. Copy that value into `descriptor_fingerprint` and restart again. The daemon
   reports one mismatch per start, so repeat this step for each new profile.
4. To extract documents, copy the `[retrieval_profiles.ocr]` and
   `[processing_profiles.ocr]` blocks from the
   [Mistral example](../configuration.md#document-ocr-with-mistral), set
   `rendition` to your profile name and `retain_provider_markdown` to `false`,
   restart, then run `docbank processing plan` and `docbank processing build` as
   shown there.

The fingerprint depends on `max_document_bytes` and `max_units`. If you change
either one, restart and copy the newly reported value.

For another local extractor, use the same block and steps with a different
profile name and these values:

| Extractor | `adapter_contract` | `descriptor_id` | Limits |
| --- | --- | --- | --- |
| PDF text | `docbank-pdftext-rendition/v1` | `pdftext.in-process-v1` | `max_units` is the page limit, from 1 through 100000 |
| Plain text | `docbank-plaintext-rendition/v1` | `plaintext.in-process-v1` | `max_document_bytes` is at most 16777216; `max_units` does not affect the fingerprint |

## Local MHTML rendition

For saved web pages and Confluence Word exports, use the
[EPUB configuration steps](#local-epub-rendition) with the profile name
`mhtml`, adapter `docbank-mhtml-rendition/v1` and descriptor ID
`mhtml.in-process-v1`. Set `max_units = 1`. A configured reader returns a single
section. Set `max_unit_runes` equal to `max_document_chars` to avoid a lower
character limit. For pages with more than 4,000,000 bytes of text, use the
built-in reader, which splits the text into sections before indexing it.

For `max_document_bytes = 16777216`, the qualified descriptor fingerprint is
`af38f519a8ca408a756793a17c6832e970554ce89fa1d2fbd8f3ddf8c2bc7525`.
Changing the byte limit changes the fingerprint. See
[local web archive extraction](../document-understanding.md#extract-saved-web-pages-locally)
for supported inputs and limits.

## Local PDF text rendition

To read PDF text locally, use `docbank-pdftext-rendition/v1` with descriptor ID
`pdftext.in-process-v1` and trust boundary `local_process`. Set
`max_document_bytes` from 1 through 524288000 and `max_units`, the page limit,
from 1 through 100000. To find `descriptor_fingerprint`, follow the
[steps for EPUB](#local-epub-rendition), but take the value from the daemon log,
because the daemon starts with this profile off instead of refusing to start. Request the `structured_evidence`
artifact role and select this rendition from a processing profile, as you do for
EPUB.

The Linux qualification processes a 500-page, 31 MiB scan in about a minute.
Daemon authorizations expire after ten minutes, so a job can run out of time
below the configured page limit.

This provider reads the existing text layer and the values of filled text and
choice fields, except password and hidden fields. An upgrade that changes how
text is read also changes the descriptor fingerprint. The daemon then turns the
profile off, warns in its log with the expected `descriptor_fingerprint`, and
starts without it. Watched folders keep importing, but files that arrive
meanwhile are not processed with this profile. Copy the value into your
configuration and restart to turn the profile on again. The built-in PDF text
profile is not affected. Each page with zero native
characters records a `no_text_layer` omission, and pages whose extracted text is
empty or contains only whitespace and control characters record a
`no_readable_text` omission. An entirely image-only PDF completes with an empty
Markdown body and retained page omissions. The provider refuses encrypted PDFs.
For admission and execution limits, see
[local PDF text extraction](../document-understanding.md#extract-pdf-text-locally).

## Credentials and hosted runtimes

For text embedding services, prefer Kit's
`[embedding_profiles.<name>.embedder]` settings. They support typed API-key
references to an environment variable or a private file. Existing flat embedding
settings and named environment credentials remain supported as legacy input. For
the fields, conversion rules, and adapter limits, see
[text-service configuration](../configuration.md#text-service-configuration).

Each `[credential_bindings.<name>]` entry names one environment variable.
`config.toml` holds only that environment-variable name. The secret value stays
in your environment, and only the selected provider adapter resolves it. Do not
put API keys in a processing profile, fingerprint, plan, provider receipt,
backup, or source-controlled configuration.

An embedding profile can set deployment controls for its runtime, including its
endpoint, model revision, deployment epoch, capability manifest, request size
limits, timeouts, allowed CIDRs, SPKI pins, and proxy policy. The daemon
validates these controls before creating a hosted provider, and it refuses
redirects and unexpected provider behavior according to the adapter contract.

You can use the same deployment-local boundary in a rendition profile for audio
and video transcription. Set `adapter_contract` to `docbank-docling-asr/v1` for
WAV and MP3, `docbank-docling-asr/v2` to include M4A, or
`docbank-docling-asr/v3` to add MP4 sound-track transcription alongside all
three audio formats. Bind `credential:<name>` and add a `runtime` block with the
Docling origin, request and polling bounds, allowed CIDRs, proxy mode, and
transport timeouts. The adapter publishes generated `media-transcript/v1`
evidence. Its plan
discloses the destination before consent, and provider responses do not become
portable policy. Set the rendition's `max_transcript_chars` independently of
each processing profile's `max_document_chars`. If no processing profile selects
a runtime, that runtime stays staged. Use `docbank-docling-asr/v4` to add
qualified AAC MOV files. v3 and v4 each require provider-host FFmpeg and their
own consent. Size upload, response, and timeout bounds for the video; embedded PNG
frames count against the 512 MiB response ceiling at their base64-encoded size.
For disclosure-fingerprint calculation and the restriction on sharing a
descriptor across deployments, see the
[audio and video configuration reference](../configuration.md#audio-and-video-transcription).

To convert documents with an external service, configure Docling with
`adapter_contract = "docbank-docling-document/v1"` or Mistral OCR with
`adapter_contract = "docbank-mistral-ocr/v1"`. Mistral accepts PDFs and requires
a capability manifest, the EU endpoint, and a request timeout of at most ten
minutes. After a model re-pin, re-probe and recompute the descriptor and
disclosure fingerprints. See the
[Docling](../configuration.md#document-conversion-with-docling) and
[Mistral](../configuration.md#document-ocr-with-mistral) configuration
references for details.

To convert on a separate operator machine with durable recovery, select the
`docbank-worker-document/v1` or `docbank-worker-asr/v1` contract instead. Both
require the authenticated conversion worker, its bounded inputs, and
`trust_boundary = "operator_network"`. See
[Route a Docbank profile to the worker](conversion-worker.md#route-a-docbank-profile-to-the-worker).

The embedded Go API follows the same boundary. You pass provider values and
their secret handling directly through `ProcessingOptions`, while
`document.ProcessingProfileV1` remains immutable non-secret policy. Any caller
must supply the matching providers and tokenizers for the profiles it exposes.

## Retention is configuration, not a cleanup promise

`retain_sanitized_markdown`, `retain_provider_markdown`, and
`retain_typed_artifacts` control what a profile retains. They appear in the
reviewed plan and participate in its fingerprint. Changing them produces a
different plan, and it does not erase existing derivative records or backup
snapshots. To remove live derivative data, use the previewed derivative-purge
workflow. To remove retained snapshots, apply your backup repository's own
expiry or deletion process.

For daemon and vault settings, see the general
[Configuration](../configuration.md) reference. For the preview-and-run
workflow, see [Document processing](document-processing.md).
