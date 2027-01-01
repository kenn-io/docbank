---
title: Changelog
description: Release history.
---

# Changelog

This page records user-visible changes in every tagged release. Docbank remains
pre-1.0, so public interfaces may still evolve, but vaults created by v0.9.0 and
later are within the
[storage compatibility boundary](architecture/storage.md#released-upgrades).

## Unreleased

### New features

- See a one-time mention of the Kenn app private beta after
  `docbank daemon start` or in the web app. Set `KENN_NO_PROMO=1` or
  `disable_promo = true` to never see it (see
  [Kenn app notice](configuration.md#kenn-app-notice)).
- Keep document content for an embedded PostgreSQL vault in Google Cloud
  Storage or Amazon S3 with `InitializePostgresObjects` and
  `OpenPostgresObjects` (see
  [Keep content in an object store](embedding.md#keep-content-in-an-object-store)).

## [v0.22.0](https://github.com/kenn-io/docbank/releases/tag/v0.22.0) — 2026-12-23

### Upgrading

- Opening a v0.20.0–v0.21.0 SQLite vault automatically upgrades the database to
  schema v52 and keeps a `<database>.schema-v50.bak` backup copy until you
  remove it while the daemon is stopped. Older binaries cannot open upgraded
  vaults. Existing vector indexes rebuild from retained vectors on first start
  without calling a provider.
- Nightly SQLite vaults on schema v51 also upgrade to v52 and retain a
  `<database>.schema-v51.bak` recovery copy until you remove it while the daemon
  is stopped.
- Embedded PostgreSQL vaults require closing the vault and running
  `SetupPostgres` and `GrantPostgresRuntime` as the schema owner before
  reopening. Explicit semantic search, similar documents, and explicit
  `answer_question` profiles on PostgreSQL now require `pgvector` 0.8.0 or later
  (see [Use a PostgreSQL vault](embedding.md#use-a-postgresql-vault)); without
  it, they report `vector_backend_unavailable`, automatic and hybrid MCP
  searches fall back to keyword search, and ordinary text search still works.
- The `supplied-captions` profile moves to v2. After upgrading,
  `supplied-captions` users must plan and grant consent again, then retry failed
  or queued caption work.
- Building from source on Linux now requires SQLite development headers (such
  as `libsqlite3-dev`); Windows builds now open vaults with the pure-Go SQLite
  adapter.
- If you run the local `deploy/glmocr` service, rebuild its container image
  (its deployment fingerprint changes to `ef1d6a22b4e8`).

### New features

- Semantic search, similar documents, and face matching now use `sqlite-vec`
  (SQLite) and `pgvector` (PostgreSQL), removing the 512 MiB index cap so large
  libraries stay searchable with incremental updates.
- Search photos by meaning locally in **Photos → Meaning** and **Hybrid** when
  search by meaning is on, with no external image service required (downloads
  about 650 MB of models on first search).
- Read text from scanned PDFs (first 20 pages) by turning on **Scanned PDFs**
  in **Settings → Photo descriptions** when an image reader is available, and
  let a managing app supply an image reader via `[image_reader]` (see
  [OCR](usage/document-processing.md#ocr)).
- Connect to an embedding server that requires an API key by passing
  `--embedding-api-key-file <file>` to `docbank processing local`; Docbank saves
  the secret file's path rather than the key (see
  [Set up local text search](usage/document-processing.md#set-up-local-text-search)).
- Jump straight to any month on the **Photos** timeline without waiting for
  newer pages to load (`jump_month` on the photo query API, with **Show newer
  photos** to reload from the top).
- Save your draft privately to a local file when `docbank document edit` hits a
  revision conflict with `--recover-to <file>`; without the flag, the error now
  states when changed edits were discarded.
- Check vault readiness in containers with `docbank daemon status --ready` (now
  the container image's built-in `HEALTHCHECK`), or run Docbank with a read-only
  inbox and optional Caddy HTTPS proxy using `deploy/compose` (see
  [Run with Compose](usage/containers.md#run-with-compose)).
- Look up whether Docbank already has Markdown for a document without
  re-converting it via `POST /api/v1/renditions/resolve`, MCP
  `resolve_rendition`, or Go `Vault.ResolveRenditions`.
- Reuse existing embeddings across document versions with matching inputs in
  the same vault instead of re-embedding them; `docbank processing status` now
  reports `embedding inputs reused` and `provider calls` separately.
- List committed rows from a failed or cancelled package import with
  `docbank package receipts <package-id>` or
  `GET /api/v1/packages/by-id/{package_id}/receipts` (see
  [Check which package rows survived a stopped import](usage/importing.md#check-which-package-rows-survived-a-stopped-import)).
- Run local image OCR on PNG, JPEG, and WebP images on smaller GPUs, Apple
  Silicon, or CPUs through `llama.cpp` with `glmocr.LlamaClient` (see
  [Run GLM-OCR with llama.cpp](https://github.com/kenn-io/docbank/blob/v0.22.0/docs/document-understanding.md#run-glm-ocr-with-llamacpp)),
  and build `deploy/glmocr` on `amd64` Linux hosts.
- Mask individual words in native PDF redaction on Docbank-rendered email PDFs
  that contain bulleted lists or attachment inventories.

### Improvements

- Emptying trash in SQLite vaults with many records is much faster (existing
  vaults build the new indexes in the background after opening), and listing
  later pages in default path order stays fast past the first page in vaults
  with folders.
- Reserving Bates numbers checks up to four PDFs concurrently, PDF redaction
  page verification compares pixels a row at a time, long-document chunking uses
  less memory, large SQLite export planning is faster with less memory, small
  collection quality reports in large vaults load faster, recent face-name
  suggestions load faster for frequently tagged people, and filtered Photos
  searches load their first page, counts, and timeline sooner.
- When some documents have no searchable text, **Create report** in **Searches**
  now directs you to open **Options** and choose **Count available text** (or
  names the report to reuse as a draft for a revised report), and **Recent
  reports** shows each report's date range and wraps cleanly on phones.
- The Jobs drawer and `docbank watch list` now show a watcher as **Checking**
  (`checking: true` on `GET /api/v1/jobs`) while it opens and first scans its
  folder instead of **Idle**, and explain how to allow folder access and restart
  Docbank if reading is refused.
- Strict `docbank package import` failures caused by a source change or removed
  file after preflight now report `failure_code: source_changed` with a recovery
  hint.
- The MCP `find_conflicts` tool description and agent search guide now document
  its required profile, single scope, 1–20 limit, and result statuses.

### Bug fixes

- Imported email whose body names no charset, an unknown charset, or UTF-8 or
  US-ASCII by mistake is now readable and searchable (valid UTF-8 is preserved,
  other bytes fall back to Windows-1252 with a warning and original bytes kept,
  and existing email reindexes in the background), and searching now finds
  imported email by words in `From` and `Subject` as well as the body.
- `docbank email mailbox import --dest` now creates the destination folder and
  any missing parent folders (`--preview` creates none).
- Photos taken across time zones or in a same-second burst now sort in true
  capture order using EXIF time zone and subsecond tags (existing vaults
  re-extract originals once).
- Captions whose last line runs past the end of a recording now produce a
  searchable transcript instead of failing with `rendition job is terminal`.
- Fixed degraded semantic search results when using `EmbeddingGemma 300M` or
  `Nemotron 3.5 Embed 1B` on a shared embedding server.
- Search by meaning in the web app now shows an error when the only match fails
  to load instead of "No matching documents", and lists remaining matches under
  a notice when only some fail.
- A PDF's **Text** tab now keeps showing its extracted page text when built-in
  search by meaning is enabled, and search views explain that PDFs are not
  covered by built-in search by meaning yet.
- Emails show the PDF render button and paper picker only when an email PDF
  renderer is configured; retained email PDFs remain downloadable.
- Exports blocked by occupied retained job slots now return `409 export_capacity`
  with recovery guidance instead of `413 export_limit`, and `docbank document
  get` and `docbank export download` reject destinations ending in a path
  separator, `.`, or `..` even with `--overwrite`.
- Package imports with an invalid destination or operation ID now return HTTP
  `422 validation` instead of HTTP 500, interrupted file lookups during package
  import are retried instead of reporting a source change, and MCP
  `read_document_content` returns `download_selection_stale` or `not_found` for
  a stale or missing original selection instead of an internal error.

## [v0.21.0](https://github.com/kenn-io/docbank/releases/tag/v0.21.0) — 2026-12-14

### Upgrading

- Built-in search by meaning switches its default local model from Nomic to
  Granite 30M (~87% less indexing CPU); stock Nomic setups migrate and rebuild
  in the background on next start (using keywords until ready), while
  customized setups keep their model.
- Secret files (`DOCBANK_API_KEY_FILE`, `DOCBANK_MCP_HTTP_TOKEN_FILE`,
  `docbank push --api-key-file`, `pdf_passwords_file`, and Kata `api_key_file`)
  now share one [safety rule](configuration.md#secret-files), allowing mounted
  Kubernetes and Docker Swarm secrets while rejecting looser permissions and
  pipes.
- Opt-in QuickTime (`.mov`) transcription (`docbank-docling-asr/v4`) and
  automatic MP4 video embedding (`original_file_automatic`) each require fresh
  consent; existing MP4 or explicit-only grants do not carry over.
- In the web app, **Advanced** is renamed to **Filter**, and **Settings** moves
  from the header gear icon to the sidebar.
- `docbank document add ""` and `docbank search ... --under ""` now exit with
  code 2 instead of targeting the working directory or whole vault; pass `.` to
  import the current directory.
- Building from source now requires Go 1.27.5 (including Go 1.27.5 and
  `golang.org/x/net` v0.64.0 security fixes); no database migration is required.

### New features

- Read hosted vaults from local MCP agents (`list_hosted_vaults`,
  `search_hosted_vault`, `list_hosted_folder`, `read_hosted_document`) using
  this computer's approval.
- Author, verify, approve, rebind, and match versioned Markdown
  [answer cards](cli-reference.md#docbank-cards-check) with `docbank cards` and
  MCP `match_answer_cards`.
- Opt into a local
  [private search miss log](configuration.md#private-search-miss-log)
  (`[miss_log]` and `docbank miss-log`) to record, label, and export empty
  searches.
- Look up live current documents by SHA-256 hash (and optional byte size) via
  `GET /api/v1/content-references?live_current=true` and MCP
  `find_documents_by_hash`.
- Pass up to eight key `terms` to MCP `answer_question` to retrieve passages
  when a document uses different words than the question, and see the applied
  reranker's `profile_id` on reranking receipts in `POST /api/v1/search`,
  `docbank search --json`, MCP `search_documents`, and `answer_question`.
- Transcribe QuickTime (`.mov`) movies through Docling with
  `docbank-docling-asr/v4` (see
  [Audio and video transcription](configuration.md#audio-and-video-transcription)).
- Automatically embed eligible MP4 videos (up to 20,000,000 bytes / 20 MB)
  across a vault with `auto_discover_video = true` on a Voyage `original_file`
  binding (see
  [Automatic MP4 embeddings](configuration.md#automatic-mp4-embeddings)).
- Use Nemotron 3.5 Embed 8B on a shared Kennembed server for semantic text
  search via `docbank processing local --embedding-server` (see
  [Set up local text search](usage/document-processing.md#set-up-local-text-search)).
- Configure photo maps (**Geoapify** or **USGS**) in
  **Settings → Photos → Maps**, turn on built-in search by meaning directly from
  the web search hint, and inspect search-by-meaning status (including withdrawn
  consent) with `docbank daemon status --json`.
- Reopen an unsent term-report, saved-query, or highlight-list form from the
  same search in the web app to get back what you typed, with a warning when
  saving would replace a newer version.
- Mask individual words in native PDF redaction on pages with thin table or
  horizontal rules, thin stroked rectangular or rounded frames, and invisible
  opaque-white paths instead of requiring a whole-page mask.
- Read Kata issue evidence across any visible project, and append citations to
  additional projects listed in `[integrations.kata] allowed_projects` (see
  [Cite documents in Kata](usage/kata-evidence.md)).

### Improvements

- Large photo libraries browse, filter, and search 3x–5x faster.
- SQLite lexical searches fenced with `fence.content_version_ids` stay fast up
  to 4,096 IDs instead of timing out on common terms.
- Failed loads in folders, tags, searches, **Similar documents**, **Permanent
  audit history**, **Collection quality**, and the search banner now offer
  **Try again**, **Similar documents** links to **Set up search by meaning**,
  and expired frozen photo results offer **Refresh results** while keeping your
  album name.
- Returning to the Docbank browser tab automatically refreshes the open folder
  or tag and keeps the selected document when it is still present.

### Bug fixes

- PDFs with ordinary clickable links, such as receipts, invoices, and
  statements, no longer fail processing with `external_reference`.
- Opening a search result no longer fails with HTTP 409 while background
  indexing runs.
- PDFs without saved page images now display in **Preview** (up to 64 MiB)
  instead of "Page runtime unavailable", the **Text** tab and search preview
  show saved text without Markdown escape marks, the file list keeps your sort
  order across folders, tags, and restarts, and **Redact PDF** appears only once
  the page helper passes its startup check.
- Watched folders accept quoted paths copied from Windows Explorer, and dated
  search reports keep timestamps on the right local day across clock changes.
- MCP `get_document` returns `stale_version` on replaced or trashed versions,
  `list_documents` rejects `.` and `..` path segments as invalid arguments, and
  multi-profile keyword fallback reports `keyword_only_across_profiles` instead
  of naming an arbitrary profile.

## [v0.20.0](https://github.com/kenn-io/docbank/releases/tag/v0.20.0) — 2026-12-08

### Upgrading

- Opening a v0.17.0–v0.19.0 SQLite vault automatically upgrades storage schema
  v48 to v50 through the deterministic JSONL cutover and keeps a
  `<database>.schema-v48.bak` recovery copy until you remove it while the daemon
  is stopped. Older binaries refuse schema v50 vaults and refuse backups
  containing `node_supersession` or `node_effective_window` records. During an
  upgrade, the daemon now publishes its runtime record immediately behind a
  startup handler and runs the cutover in `maintenance:schema-upgrade`,
  returning HTTP 503 with `Retry-After` on vault data routes until ready.
- Upgrade a numbered embedded PostgreSQL catalog by closing the vault and
  running `SetupPostgres` and `GrantPostgresRuntime` as the schema owner before
  reopening. Migration `000005` adds two indexes on `embedding_jobs`, during
  which writes to that table wait; migrations `000006` and `000007` add document
  validity tables and watch-embedding admission provenance.
- Release binaries from this release leave newer release daemons running and
  exit with a message to update (returning `daemon_version_order` to MCP
  callers). Earlier binaries retain their old behavior, and
  `docbank daemon restart` still replaces any daemon.
- The MCP bundled-guides tool is renamed from `docbank.skills` to
  `docbank_skills` for broader MCP client compatibility. Update clients or
  prompts that call `docbank.skills` directly.
- Voice memo transcript read responses now require `contract_version` and add
  source hashes, checksums, and `speech_state`. M4A transcription uses
  `docbank-docling-asr/v2` and opt-in MP4 sound-track transcription uses
  `docbank-docling-asr/v3`; existing v1 consent grants never cover M4A or MP4
  and require a reviewed plan and fresh consent after switching.

### New features

- Browse, search, preview, verify, download, and upload documents in configured
  hosted vaults from a local `docbank web` session using the sidebar vault
  switcher, or open a provider or vault directly with
  `docbank web --provider <name> [--vault <id-or-name>]`. Approval links are
  validated against `browser_origin`, and the first upload requests upload
  approval while keeping queued files in place. See
  [Open a hosted vault in the web application](usage/providers.md#open-a-hosted-vault-in-the-web-application)
  and [Open a hosted vault](usage/web.md#open-a-hosted-vault).
- Configure backup folders, manual backups (**Back up now**), backup schedules,
  date-search time zone, photo display and Hidden unlock defaults, watched
  folders (**Settings → Watched folders**), and **Search by meaning** from the
  gear icon in the web app, where **Protected folders** also moves for status
  inspection and audit verification. **Restart Docbank** restarts a local daemon
  and signs the browser back in after Search by meaning or watched-folder
  changes. See [Change settings](usage/web.md#change-settings).
- Declare that one document replaces another (`docbank document supersede`) and
  set inclusive effective date windows (`docbank document effective`), then
  check standing on any date with `docbank document validity`. Processing search
  and MCP `search_documents` now rank in-force documents ahead of superseded,
  expired, and future documents, name current successors, and evaluate standing
  on a chosen date with `--as-of YYYY-MM-DD` (or `as_of` in HTTP and MCP).
  Audited vaults reject validity declarations. See
  [Document validity](usage/organizing.md#document-validity) and
  [Search by effective date](usage/search.md#search-by-effective-date).
- Read a document version's derived dates, primary date, people links,
  assertions, and unresolved names through `docbank document dates`,
  `docbank document people`, `GET /api/v1/versions/{version_id}/dates` and
  `/people`, and MCP `get_document_dates` and `get_document_people`. Safe
  disclosure is the default; only API-key callers can request full disclosure
  (`--full` / `disclosure=full`). See
  [Read a document's people](usage/people.md#read-a-documents-people) and
  [MCP setup](usage/mcp.md).
- Combine up to 16 completed numbered redactions (up to 64 pages total) into one
  ordered, verified recipient ZIP directly from **Productions → Combine
  recipient ZIP** in the web app.
- Save a deterministic, recipient-safe Markdown delivery cover sheet listing
  archive, receipt, load-file, mapping, and per-document hashes alongside a
  recipient ZIP via `--cover-sheet` on `docbank redaction package`,
  `cover_sheet_path` on MCP `export_recipient_package`, or **Save cover sheet**
  in the web app.
- Verify saved recipient ZIPs offline without a daemon or vault access with
  `docbank redaction package verify <recipient.zip>` (structural and hash
  checks, or full PDF mask, reviewed text, and Bates footer checks with
  `--selection`). See
  [Package completed numbered PDFs for a recipient](usage/document-processing.md#package-completed-numbered-pdfs-for-a-recipient).
- Open text search results in the web app directly into verified text in
  **Preview**, centered on and highlighting the first literal match, with match
  steppers, on-demand **Find in document**, and an **Original** or **Email**
  toggle when a separate visual preview exists. See
  [Web application](usage/web.md#download-verified-content).
- Transcribe M4A voice memos with `docbank-docling-asr/v2` and opt-in MP4 sound
  tracks (single AAC or ALAC audio track) with `docbank-docling-asr/v3`.
- Search selected recording transcripts by meaning (semantic and hybrid). Set
  `supplied_media_embedding_profile` to enable embeddings for supplied
  transcripts; generated ASR transcripts use embedding bindings configured and
  processed under their own profile.
- Let watched files whose profile publishes text or transcripts join similarity
  search automatically after granting separate watch-embedding consent with
  `docbank processing consent-watch-embeddings`. Missing or revoked consent
  keeps renditions available without sending chunks for embedding. See
  [Watched inboxes](configuration.md#watched-inboxes).
- Preview which text and media embedding lanes local setup would move or keep
  before changing the vault with `docbank processing local --dry-run --json` or
  `POST /api/v1/processing/local/lanes`. See
  [Set up local text search](usage/document-processing.md#set-up-local-text-search).
- Follow a shared embedding server recorded by another tool on the same computer
  that lists Docbank, indexing through it at the next daemon start and showing
  its address in **Settings → Search by meaning**. Configured Docbank providers
  still take precedence.
- Route opted-in document jobs and WAV/MP3 recordings up to one hour to a
  separate durable conversion worker using `docbank-worker-document/v1` or
  `docbank-worker-asr/v1` (`trust_boundary = "operator_network"`), with
  request-key recovery after lost replies or restarts. See
  [Run a bounded conversion worker](usage/conversion-worker.md).
- Turn on local face suggestions from **Photos → People** in the browser after
  reviewing the remaining model download size and processing scope, including
  Hidden photos. See [Face suggestions](usage/people.md#face-suggestions).
- Enter a locked PDF's password directly in the browser processing dialog, even
  when a password file cannot be read; updating a configured password file also
  retries PDFs that automatic extraction skipped. See
  [Process a version and read its text](usage/web.md#process-a-version-and-read-its-text).
- On an empty vault, the web app explains what Docbank keeps, offers direct
  actions to upload files, upload a folder, **Watch a folder**, or import a
  mailbox alongside a copyable terminal command and coding-agent prompt, and
  loads the listing automatically when you return to the window after a terminal
  or agent import. An empty **Imports** page now guides you to **All files**.
- Page through recoverable items in **Trash** 100 per page with **Previous** and
  **Next**, keeping your place when restoring items; the Trash HTTP API
  paginates the same way.

### Improvements

- Mask individual words in browser-printed PDFs without space-edge gaps, accept
  verified browser `/ActualText` ligatures as well as LaTeX and LibreOffice
  font-mapped ligatures (`ff`, `fi`, `fl`, `ffi`, `ffl`, `st`), and prepare
  LibreOffice PDFs whose page boxes carry extra decimal precision (such as
  LibreOffice A4 exports).
- Keep `docbank daemon start` and `docbank daemon run` responsive on large or
  upgraded vaults: during a schema upgrade, the daemon binds its listener and
  publishes its runtime record immediately behind a startup handler while
  `maintenance:schema-upgrade` runs. On every start, optional external tool
  probes (`probe:email-pdf`, `probe:page-runtime`) launch asynchronously during
  vault initialization without blocking readiness, and non-hinted SQLite index
  builds, legacy plain-text migration, and batched photo metadata refresh start
  as supervised background jobs after runtime-record publication.
- Upgrade large vaults faster: indexing deferred photo references cuts a
  synthetic 300,000-file vault upgrade from 57 minutes to 11 minutes (5.0x
  faster), and avoiding duplicate email-generation validation trims a synthetic
  300,000-file mixed-vault open from 8m55 to 7m48 (1.1x faster).
- Reuse photo facet totals instead of recounting matches on the first page of a
  filtered photo search, cutting a 100,000-photo search with five filters open
  from 8.2 s to 6.6 s (1.2x faster).
- Retry transient scan or job-claim failures in `extract:plain-text` and
  `process:renditions` (such as a full disk that clears) with backoff up to two
  minutes instead of stopping until a daemon restart, keep embedding indexing
  retrying through brief storage outages (up to 30 seconds between tries,
  showing `Degraded` in Jobs), and read past targets waiting out a retry so
  newly imported items start within seconds.

### Bug fixes

- Keep automatically started daemons running while mailbox imports and other background jobs are working.
- Retry a rejected embedding provider key hourly and show the error in jobs.
- Keep retrying search-by-meaning embeddings after a provider outage, every
  10 minutes at most, so documents index once the provider answers. `docbank
  jobs` and the Jobs panel show the embedding worker waiting meanwhile.
- Retry a stalled or interrupted cursor answer during `docbank push --watch`. A
  one-shot push now reports the interruption.
- End uploads after five minutes without data, so a stalled sender cannot block
  vault maintenance and other writes indefinitely.
- Process scanned PDFs with JBIG2 or JPEG 2000 page images using Docling
  document and Mistral OCR profiles. `processing plan` used to refuse them with
  `unbounded_media_family`.
- Renew a hosted vault's credential and send the request once more when the
  hosting service refuses the credential, instead of answering
  `credential_refused` at once. Reads and the first contact with the vault are
  sent again; requests with a body, such as uploads, are not.
- Defer scheduled packing (`storage:pack`) immediately when Kit's storage
  maintenance lease is busy so uploads, edits, and other writes no longer fail
  with `503 maintenance_busy`.
- Detect media types from the first 512 bytes when browser or Go uploaders omit
  or mislabel them (such as `README`, `.md`, `.yaml`, `.jsonl`, `.xml`, or
  `.csv`), and allow XML text extraction and browser text preview for those
  formats.
- Refuse PDF text objects that paint glyphs without characters of their own
  (such as later objects inside a multi-object `/ActualText` span) as unordered
  gaps requiring a whole-page mask, preventing unreviewed text from surviving
  redaction.
- Count matches and extract content dates for migrated plain-text files in
  unconfigured search exports (`docbank report create`) after startup migration
  or a daemon restart.
- Upload a pending watched file in `docbank push --watch` automatically once its
  trashed document is restored, instead of waiting for another edit or restart.
- Ignore transient vault files (such as temporary runtime records) when checking
  vault directories at watch startup so watched inboxes no longer stop with
  `no such file or directory`.
- Continue daemon startup past leftover blob staging files that cannot be
  removed, logging one warning and retrying cleanup on the next start.
- Wait for canceled SQLite read transactions to finish rolling back before
  `Vault.Close` releases the vault lock, preventing `database sidecar -wal
  exists` failures on immediate `OpenContentReader` calls.
- Stop suggesting a nonexistent `--overwrite` flag when
  `docbank redaction package` refuses an existing recipient ZIP or
  `--cover-sheet` path.
- Load kit-ui's named theme stylesheet so embedded Docbank pages honor a host
  page's requested theme (such as `quiet`) in dark and light mode.

## [v0.19.0](https://github.com/kenn-io/docbank/releases/tag/v0.19.0) — 2026-12-02

### New features

- Read and add documents in a vault hosted by a provider from a program on your
  computer. Call the local daemon at
  `/hosted/<provider>/<vault ID>/api/v1/...` with the daemon's API key; the
  daemon opens the vault through the provider's helper and asks for upload
  approval only on the first upload. Browser sessions cannot use these
  addresses, and the web app and CLI cannot choose a hosted vault yet. See
  [Use a hosted vault](usage/providers.md#use-a-hosted-vault).
- Connect to a service that hosts your vaults with
  `docbank provider configure --json`, then list the vaults you can open with
  `docbank provider vaults <name>`. Docbank asks a helper program that the
  service installs and needs no password of its own. Connections are saved in
  `providers.toml`, which you can move with `DOCBANK_CONFIG_HOME`. See
  [Hosted vault providers](usage/providers.md).
- Check that a hosted vault provider lets this computer use a vault with
  `docbank provider access <name> <vault>`. The command waits while you approve
  in the browser, 5 minutes by default with `--wait`, and never prints the
  credential. Helper authors can implement `open`, `renew`, and `release` and
  try them against the example helper in the
  [provider guide](usage/providers.md#try-the-example-helper).
- Serve browsing, search, document reads, and uploads from an embedded Go vault
  to your own clients with `Vault.NewHTTPService`. Your program authenticates
  each request and accepts or refuses each upload after its bytes are verified.
  Every response is marked as an attachment, so uploaded HTML and SVG are not
  displayed as pages. See
  [Serve the HTTP API from your own server](embedding.md#serve-the-http-api-from-your-own-server).
- Find plain-text files by their contents in a vault opened from the Go library.
  An embedded vault now runs plain-text extraction itself until it closes. Other
  formats still need a processing profile.
- Search documents by when they were written and emails by when they were sent
  with `date:` and one day or an inclusive `A..B` range, and narrow with
  `date_kind:` or `date_precision:`. Sort by **Document date** in either
  direction, with undated documents last. An optional `timezone` sets the zone;
  otherwise `[web] timeline_timezone` applies, defaulting to `UTC`. See
  [Searching](usage/searching.md).
- Build and download a verified recipient ZIP for a completed numbered redaction
  from **Productions**, through exact-Bates lookup or the list. Choose the saved
  private preparation, masks, and review files; the browser refuses mismatched
  files before uploading anything.
- Save and load `masks.json` files while editing masks in browser PDF redaction
  with **Save JSON** and **Load JSON**. Load masks drafted with
  `docbank redaction resolve` or MCP `resolve_native_pdf` to inspect, adjust,
  and number them in the browser. Files bound to another PDF or version are
  refused, and replacing existing masks asks for confirmation first.
- Read Docbank's workflow, search, and processing guides from an MCP client with
  the `docbank.skills` tool. Call it with no arguments to list the guides, or
  with a `name` to read one. See [MCP setup](usage/mcp.md).
- Move supported Voyage bindings in profiles with active processing consent to
  an embedding server with `docbank processing local --embedding-server`,
  `--embedding-model`, and `--embedding-dimensions`. The preview names the
  profiles that will move, and a failed check or rebuild keeps the previous
  choice. Voyage keeps contextual text, GIFs, files over 20 MiB, PDFs over six
  pages, and MP4s over two minutes. See
  [Set up local text search](usage/document-processing.md#set-up-local-text-search).
- Search images, scans, and short MP4 clips through a Kit media service that
  supports media. The profile accepts PNG, JPEG, and WebP images, PDFs of up to
  six pages, and MP4s of up to two minutes, each up to 20 MiB.
- Save a verified, unnumbered redaction ZIP from a preparation, masks, and
  review with MCP `render_native_pdf`. The ZIP holds the redacted PDF, sanitized
  text, and receipt, and the tool verifies the saved PDF before publishing it.
- Turn a saved preparation and explicit masks into the review file for Bates
  numbering with MCP `resolve_native_pdf`. If a mask reaches neighboring text,
  the tool saves an expansion proposal for you to inspect before you edit the
  masks and resolve again.

### Improvements

- Refine semantic searches without waiting for Docbank to reopen the vector
  index on every query. With a 64.7 MB synthetic index, the median later query
  drops from 489 ms to 3.9 ms, 125x faster.
- Restart the daemon or re-add a finished folder without Docbank copying files
  of 64 KiB or more that it already stores to staging. Docbank hashes a file
  whose size matches a stored version and reuses the stored copy only when the
  hash matches.
- Skip creating a new collection or revision change during an unlabeled rescan
  of unchanged files. In a rescan of 2,002 unchanged files, database and WAL
  writes drop from 722 MB to 66 KB. Labeled scans still record unchanged files.
- Start Docbank faster on Windows with large vaults. Startup skips permission
  resets on files that already have the right permissions. With 150,000 files,
  `docbank daemon start` drops from 13.6 s to 0.45 s, 30x faster, median of two
  runs.
- Save other changes in an embedded vault while `Vault.TransferEML` reads and
  decodes a message. In a 14,000-file test vault, the median `MkdirPath` call
  during transfers drops from 150 ms to 0.49 ms, 306x faster.
- Get the first page of a vault's root documents faster over the API and MCP.
  With 100,000 root files on PostgreSQL 16, the first API page drops from
  519 ms to 6.1 ms, 85x faster. This applies to the first unfiltered page sorted
  by path ascending, in roots with at most four live folders.
- Page through collections and large tags without waiting for a recount. In a
  SQLite vault with 1M files, a collections page after the first drops from
  1,670 ms to 30 ms, 56x faster, and the first page of a 500,000-file tag drops
  from 217 ms to 2.2 ms, 99x faster.
- See search results sooner in large vaults. The results table shows its first
  rows and adds the rest a few at a time. On a 53,712-file vault, a search
  returning 1,000 rows shows its first results in 1.3 s instead of 2.1 s, 1.6x
  faster, at a 1,280 px viewport.
- Use overlay scrollbars in desktop browsers for tables, inspectors, previews,
  modals, drawers, and photo grids. Content keeps its full width, and layouts no
  longer shift when overflow starts or stops.
- Verify unnumbered PDFs against the reviewed masks, text, and structure in
  `docbank redaction render` before saving the ZIP. Allow up to 60 seconds per
  page for this check.
- Report `504 storage_report_timeout` and name the running step when
  `docbank info`, `docbank storage status`, or `docbank storage list` runs out
  of time, instead of a generic internal error. A canceled report returns
  `408 storage_report_canceled` and stops reading the disk.

### Bug fixes

- Keep uploads fast as a vault grows. Reported vaults reached 7 to 12 s per
  upload at about 14,000 files. Existing vaults remove old search data gradually
  over the following uploads.
- Keep uploads, edits, and other writes from failing with `maintenance_busy`
  while scheduled packing waits for its turn. A scheduled pass now starts only
  when the vault is free, retries later otherwise, and shows as idle in
  `docbank jobs`. `docbank storage pack` and other requested maintenance still
  refuse writes while queued.
- Process scanned PDFs with JPEG page images using Docling document and Mistral
  OCR profiles. `processing plan` used to refuse them with
  `unbounded_media_family`. PDFs with images over the per-page allowance report
  `visual_bounds_exceeded`, and JBIG2 and JPEG 2000 images are still refused.
- Run PDFium in an interpreter on macOS so notarized macOS releases process PDFs
  without macOS killing the daemon with `SIGKILL (Code Signature Invalid)`. PDF
  rendering and text extraction on macOS are slower as a result.
- Prevent a delayed push from another computer from replacing a newer version of
  the same file. The late push fails with a revision mismatch, and pushing again
  makes that copy the newest version. Both the client and the daemon need this
  release; older clients keep last-arrival-wins.
- Retry watched imports when their processing could not be queued, backing off
  up to 10 minutes, instead of marking the file done. Jobs shows "Processing
  couldn't be queued; retrying automatically." and `docbank watch list` shows
  the detailed error.
- Wait in `docbank daemon start` for vault upgrades that take longer than 30
  seconds, until the daemon answers, exits, or you cancel. A slow upgrade no
  longer stops the daemon and restarts on each retry.
- Preserve host error responses and array schemas in Go programs that embed
  Docbank and serve their own Huma API. Importing the library or calling
  `Vault.NewHTTPService` no longer changes Huma's process-wide settings.
- Avoid 404 errors in the browser when closing the reader or changing documents
  while a preview is still downloading.
- Keep a foreground daemon started with `docbank daemon run` answering CLI and
  API requests when a supervisor or pipeline stalls its stderr. The CLI reports
  the daemon as unreachable when its ownership check times out.
- Fix `attempt to write a readonly database` failures during concurrent
  first-time opens of a vault on Windows.
- Generate people data for documents whose author name contains control
  characters, such as a trailing NUL, instead of retrying them forever. This
  also clears documents already stuck in existing vaults.
- Stop listing PNG, JPEG, and GIF pictures that an HTML email shows in its body
  as separate attachments, and omit embedded pictures from the email PDF's
  attachment list. Stored emails decode again once, and each stored file's
  metadata is rebuilt once on its next touch.

### Contributors

See the [full contribution history](https://github.com/kenn-io/docbank/compare/v0.18.0...v0.19.0).

## [v0.18.0](https://github.com/kenn-io/docbank/releases/tag/v0.18.0) — 2026-11-23

### Upgrading

- Watches now skip Syncthing partial files, Syncthing conflict copies
  (`*.sync-conflict-*`), and incomplete Chrome downloads (`*.crdownload`).
  Conflict copies are finished files, so existing watches capture fewer files.
  Files already archived stay. Set `default_excludes = false` on a watch to keep
  archiving them. `docbank push --watch` does not apply these defaults.
- A daemon started with `docbank daemon start` now runs until
  `docbank daemon stop`. `[server] idle_timeout` applies only to daemons that
  other commands start automatically. If `docbank daemon start` reuses an
  automatically started daemon, run `docbank daemon restart` to keep it running.
- Lexical search matches regular word forms, so `invoices` finds `invoice`, and
  common words such as `the` drop out when content words remain. Quote words to
  require them next to each other and in order, as in `"tax 2026"`. Recheck
  scripts that depend on exact result sets.
- After upgrading, the daemon reads the text layer of existing PDFs in the
  background so their words become searchable. New PDFs are indexed when added.
  Scanned pages still need an [OCR profile](usage/document-processing.md#ocr).
- A search-by-meaning choice recorded by another tool on this computer can turn
  on indexing at the next daemon start. Docbank downloads any missing shared
  files and indexes locally. Vaults with a configured text embedding provider
  keep it.
- Building from source requires Go 1.27.4, which fixes the `net/http`
  vulnerability GO-2026-6859.
- Usage reporting is off by default and requires opting in or setting
  `TELEMETRY_ENABLED=1`; `DOCBANK_TELEMETRY_ENABLED=0` or `DO_NOT_TRACK=1` turns
  it off. Changes to the shared setting take effect the next time Docbank
  starts.
- Updating `golang.org/x/image` to `v0.47.0` causes workers to regenerate grid
  previews for current display versions of live, included photos after
  upgrading, then reprocess their quality scores.
- Upgrade a numbered embedded PostgreSQL catalog by closing the vault and
  running `SetupPostgres` as the schema owner. For a fingerprint-only
  development catalog, restore a portable backup into a fresh versioned catalog.

### New features

- Search newly added text-based PDFs without configuring a processing profile.
  The built-in profile reads PDFs up to 500 MiB and 5,000 pages locally, and the
  Text tab shows verified page text when no profile is configured. Scanned PDFs
  still need an [OCR profile](usage/document-processing.md#ocr).
- Turn on local Search by meaning with `docbank processing local` or from
  **System → Search by meaning** in the web vault drawer. Web setup asks you to
  run `docbank daemon restart` after you opt in. Setup reuses a compatible
  Ollama `nomic-embed-text` index and its saved vectors, embedding only new or
  changed content when moving a configured profile. See
  [Set up local text search](usage/document-processing.md#set-up-local-text-search).
- Search documents with current people evidence using role terms such as
  `author:`, `from:`, `to:`, `between:`, and `mentions:`, then save or export
  the query. The People facet keeps selections through name merges. The browser
  excludes `bcc:` searches and omits people whose only evidence is Bcc from the
  People facet. See
  [Find documents by person and role](usage/searching.md#find-documents-by-person-and-role).
- Name a person in one photo and get name suggestions for unnamed faces on their
  other photos. Confirm a group of matches together, or use the People picker to
  see similar people first. Run `docbank processing faces` to see the download
  size, and unlock Hidden to see matches found only in Hidden photos. See
  [Face suggestions](usage/people.md#face-suggestions).
- Find images and memes by their visible words or possible meaning through an
  opt-in image-understanding profile. It sends original JPEG, PNG, or WebP images
  up to 16 MiB to your configured vision endpoint and saves labeled
  interpretations in the Text tab without identifying people. See
  [Image and meme understanding](configuration.md#image-and-meme-understanding).
- Send different kinds of files from one watched folder to different processing
  profiles with `profiles = { document = "docling", image = "docling" }`. New
  and updated PDFs, slides, and images queue for processing at import when the
  matching profile has consent and accepts the file. Unmapped families get
  baseline extraction. See [Watched inboxes](configuration.md#watched-inboxes).
- Select a passage in Original and choose **Mask selected text** to add one
  removable mask group. The selection must match uniquely in both the browser
  and server text.
- Reserve Bates numbers for a reviewed PDF and keep the numbered PDF in
  Productions directly from the browser. Edit the masks to number a new review
  without closing the reader, and download each numbered PDF or its recipient
  ZIP with approved text and DAT/OPT import files. Each reservation requires
  consent to retain the unredacted original indefinitely.
- Prepare a retained PDF for `docbank redaction resolve` with MCP
  `prepare_native_pdf` and `--allow-package-writes`. Select an exact content
  version and a new destination outside the Docbank data directory. The saved
  private JSON includes the PDF's original text.
- Finish a reviewed numbered PDF with MCP `publish_numbered_pdf` and
  `--allow-package-writes` after an operator reserves its range in the browser
  or CLI. Pass the saved preparation, masks, and review together to
  `export_bates_file` to check the retained PDF's masks, text, and numbers
  before saving it. See
  [Publish a reserved numbered PDF](usage/mcp.md#publish-a-reserved-numbered-pdf).
- Save an importable recipient ZIP from completed numbered PDFs and their saved
  reviews with MCP `export_recipient_package` using `--allow-package-writes` and
  the CLI's ordered selection file. Use stdio for long calls.
- Download the full original of an exact document version with MCP
  `get_original_download_url`. Each URL works once and expires after 120
  seconds. Behind an HTTPS proxy, set `[mcp.http] public_origin` to the origin
  clients use. See [Download originals](usage/mcp.md#download-originals).
- Find differing money, percentage, or duration figures in lexical search
  results with MCP `find_conflicts`. It compares complete sentences with one
  figure and the same surrounding words, and returns both passages when they
  disagree without picking a winner.
- Scope CLI (`--under`), HTTP, and MCP `search_documents`, `answer_question`,
  and `find_conflicts` searches to one folder with `under_path`. Supply an
  absolute folder path in place of `under_node_id`.
- Connect Claude Code or Codex to Docbank's read-only MCP tools with
  `docbank agent setup`. Use `docbank agent setup --check` to check setup
  without changing it, or `docbank mcp config` to configure write tools. Codex
  requires `0.164.0` or later for the required MCP feature.
- Find the right command by describing a task with `docbank cli search`, such as
  `docbank cli search "import a folder of PDFs"`. Results include help hints and
  support `--json` and `--limit`.
- Read current PDF text with `docbank rendition window` when the PDF has one
  readable rendition. When several renditions have text, the CLI lists them with
  commands to select one.
- Serve the web app under a URL prefix such as `/archive/` by setting
  `[web] base_path`. Configure the reverse proxy to preserve the path. See
  [Serve Docbank under a path](usage/web.md#serve-docbank-under-a-path).
- Connect to Kata over plain HTTP on a trusted private network with
  `[integrations.kata] trust_private_network = true`. This accepts trusted DNS
  names and private IP ranges; public IP addresses still require HTTPS, and HTTP
  carries tokens and evidence in plaintext.
- Run document conversion and WAV or MP3 transcription for up to one hour on a
  separate machine with `docbank-conversion-worker` alongside a loopback Docling
  Serve instance. Direct clients can reuse the request key to recover accepted
  jobs and retrieve results after a lost reply or restart. See
  [Conversion worker](usage/conversion-worker.md).
- Use PostgreSQL for an embedded Go vault. Initialize an empty vault with
  `InitializePostgres`, or have the schema owner restore a portable backup into
  a fresh PostgreSQL schema and a new local vault directory, then open the vault
  with a separate runtime login. Apply catalog permissions for the runtime login
  with `GrantPostgresRuntime`.
- Read verified originals from an existing SQLite vault with the embedded Go API
  `OpenContentReader`, without initializing, upgrading, or writing to it. The
  vault must be free of active owners and restores, and the system temporary
  directory and any `SQLITE_TMPDIR` must stay outside the vault. See
  [Read an existing vault without owning it](embedding.md#read-an-existing-vault-without-owning-it).
- Create a directory under an existing parent with `Vault.MkdirPath`, then
  publish email attachments into it from an embedded Go app.

### Improvements

- Learn why a text search found nothing: empty results now report files with no
  searchable text, files still being indexed, or PDF pages that need OCR. The
  CLI prints hints on stderr, `--json` adds a `hints` array, and
  `docbank processing coverage` lists page numbers that lack text for a document
  version. See
  [Why did a text search find nothing?](usage/searching.md#why-did-a-text-search-find-nothing).
- Run MCP `search_documents` without supplying a profile for semantic or hybrid
  search. Docbank picks an available profile the same way as `answer_question`
  and reports the one it used.
- Run free-text Advanced searches, saved queries, facet counts, and term reports
  faster, and show broad unfiltered terms sooner in quick search on large
  vaults.
- Search large folders in a SQLite vault faster when a term has few hits. In
  warm medians on a synthetic CGO SQLite vault, a one-hit name search in a
  folder with 100k files drops from 302 ms to 0.6 ms, 503x faster.
- Read windows of large originals faster with MCP `read_document_content`. The
  daemon stops reading at the end of the requested window.
- Open the Photos grid, date scrubber, and Filters counts faster in large
  libraries. Camera and lens filters show the first page sooner, and common
  camera or location filters finish counting sooner in libraries with many
  retained metadata versions.
- Load the alphabetical People page with photo summaries faster in large
  libraries, including locked vaults with a Hidden passcode when no photos are
  hidden.
- Show the `docbank audit enable` hint sooner when opening System's Protected
  folders with nothing protected. The warm median drops from 14.648 s to
  0.285 s, 51x faster, over five paired visits in a 28,661-file vault.
- Empty trash faster in large SQLite vaults. Emptying 500 trashed files at
  100,000 documents drops from 36.6 s to 0.9 s, 41x faster.
- Reduce idle daemon CPU use after catalog backfills finish. Catalog backfills
  wait for a committed write or restart before scanning the vault again.
- Open existing SQLite vaults with less repeated schema work in embedded Go
  apps. On CGO builds, apps that set SQLite heap limits should open their own
  SQLite connection before opening their first vault.
- Tell open Docbank tabs apart by their screen, document, or album title. Links
  to an exact document version show the version ID in the title. Hidden photo
  titles stay generic, and background Photos tabs use generic titles until
  access is checked again.
- Browse a more compact sidebar with consistent selection colors in light and
  dark mode. Touch rows keep their 44px minimum height.
- Add files or a folder from the **Add** button in the empty vault's All files
  view.
- Read clearer search, report, and document messages, including what to do when
  dates need review. `docbank search --similar-to` shows the processing plan
  command when an embedding is missing, and `docbank vault gc --run` points to
  `docbank storage repack` when pack space is pending repack.
- Display Docbank's icon and project website in MCP clients that show server
  information.

### Bug fixes

- Continue browser imports after the upload connection drops if the session is
  still valid. Docbank reconnects automatically and offers **Reconnect** if
  attempts fail. When a document upload's result is uncertain, retry checks the
  stored file before resending its bytes.
- Resume an interrupted browser photo import after a daemon restart or lost
  session when the file groups match one recorded import. Without a checkpoint,
  Docbank skips complete path-and-hash matches and rejects changed files. Choose
  the destination before adding the remaining groups.
- Keep the filtered Photos grid, tile images, and counts visible during live
  refreshes after an import.
- Check current tags on selected documents if Docbank loses the result of a tag
  change, then retry only the checked documents that still need it.
- Retry document history after a temporary connection failure without reopening
  the panel. Docbank retries once automatically and offers **Try again** if the
  retry fails. Previously loaded attachments stay visible when a later page
  fails.
- Recover from a PDF or Markdown reader load failure with **Reload Docbank**.
  Sessions opened with `docbank web` stay signed in; sign in again if you used
  an API key.
- Keep the intended page and zoom when entering and leaving PDF redaction during
  a page turn. Page turns in redaction also finish at the selected page if a
  fit-page resize happens during navigation.
- Review and redact cropped PDF pages that were refused solely because of
  coordinate rounding. Rectangle redactions also render when masks leave only
  whitespace between them.
- Release freeable memory before refusing or canceling a PDF job for memory use.
  On macOS, later PDF jobs can run after a large job frees its memory.
- Open AES-256 PDFs with passwords that contain spaces or punctuation. Docbank
  keeps trying later password entries after a rejected one.
- Count pages in native PDFs during package preflight without writing to your
  configuration directory, avoiding failures on valid PDFs when processes race
  on Windows.
- Keep page-level text and searchable OCR in Docling renditions for PDFs with
  plain pictures, scans, or tables that Docling can place on one page. Coverage
  stays partial for tables with uneven rows or nested items, tables or pictures
  with Docling descriptions, and key-value or form items. Rebuild existing
  partial renditions to get the new page text.
- Keep separate eligible copies in ordinary semantic search in SQLite vaults,
  even when the documents share chunk vectors.
- Save Voyage text embeddings when Voyage returns a valid vector with
  `"text": null`. Contextual embeddings still require Voyage to echo the exact
  input text.
- Start local text indexing as soon as its rendition is ready, even when
  plain-text extraction finishes at the same time.
- Stop or restart a daemon in a Linux container without an init process, even
  when the exited process is still waiting to be reaped. Upgrades can also
  finish their daemon stop step in this case.
- Suggest `--no-browser` when `docbank web` cannot launch a browser and warn
  that the printed sign-in URL contains browser credentials.
- Stop flashing console windows on Windows when the background daemon renders or
  stamps PDFs, and fix a Windows installer failure when extracting checked ZIPs.
- Use `docbank kata cite` with Kata v0.23.0. Docbank accepts compatible Kata API
  schemas from 0.21.0 within major version 0.
- Use the detected file type for newly published email attachments when the
  declared type is missing or generic. A specific declared type takes priority.
- Process EPUBs on hosts that lack a MIME entry for `.epub`.
- Cancel the client progress stream for backup creation, verification, restore,
  or ingest from a progress callback, even if the final response is already
  buffered. The client returns the cancellation error, and any work the daemon
  already completed remains in effect.
- Reject an `all_live` search response in the daemon client if its results come
  from more than one vault.

### Dependency updates

- Update `go.kenn.io/kit` to `v0.58.1` and `go.kenn.io/kata` to `v0.23.0`.
- Update Huma to `2.41.0`, `pdfcpu` to `v0.16.4`, `golang.org/x/crypto` to
  `v0.59.0`, `golang.org/x/image` to `v0.47.0`, `jsonschema` to `v6.0.3`,
  `goldmark` to `v2.1.13`, and `@lucide/svelte` to `1.64.0`.
- Update the shipped container's Ubuntu base image to `26.04`.

### Contributors

See the [full contribution history](https://github.com/kenn-io/docbank/compare/v0.17.0...v0.18.0).

## [v0.17.0](https://github.com/kenn-io/docbank/releases/tag/v0.17.0) — 2026-11-05

### Upgrading

- Claim each existing backup repository with `docbank backup claim` after
  upgrading.
- Run `docbank processing probe` again for any capability manifest made for the
  retired `mistral-ocr-4-0` model, then review consent.
- Many commands moved under `document`, `vault`, `email`, and `report`, such as
  `docbank document add` for `docbank add`. The
  [older spellings](cli-reference.md#command-groups-and-older-spellings) still
  work for at least one release and print a warning, so update scripts now.

### New features

- Read PDFs and Markdown inside Docbank. The PDF reader includes search,
  selectable text, thumbnails, zoom, and printing.
- Review and redact a PDF in the browser using the reader's navigation and zoom.
  Draw masks, inspect verified pages and sanitized text, then confirm a ZIP
  download. The original stays unchanged.
- Produce reviewed redactions with Bates numbers and unique page identifiers,
  and recover retained PDFs by number through Productions. Number reservation
  requires keeping the unredacted original indefinitely.
- Verify saved redaction ZIPs offline against their review files, including
  masks and searchable text. Package completed numbered deliveries with
  recipient load files using `docbank redaction package`.
- Inspect PDF encryption, signature coverage, embedded files, JavaScript, and
  launch actions. Search these recorded facts with `--pdf-filter` or web Query
  syntax. Signature coverage checks byte ranges without validating certificates
  or cryptographic signatures.
- Add web documents with
  `docbank document add https://example.com/filing.pdf --dest /inbox`. Docbank
  records the requested and final URLs, fetch time, and supplied cache headers.
  Repeating the import skips unchanged bytes.
- Upload whole folders, including subfolders, from the browser.
- Search Photos by image content with Meaning or Hybrid. When image search is
  unavailable, Photos returns metadata matches and explains why.
- Review suggested photo captions, tags, visible text, and rotation corrections
  after configuring a vision provider and granting consent. Accept or dismiss
  suggestions, with Undo for your decisions.
- Find and name faces in photos. Draw faces manually or enable detection with
  consent, then browse, rename, and merge people on the People page.
- Review suggested keeper frames within burst stacks, groups of neighboring
  shots. Library and Cull, the photo review view, support accepting or
  dismissing proposals together and undoing the decision.
- Sync photo ratings, captions, rotation, keywords, and other decisions through
  XMP sidecars, metadata files kept beside originals in the vault. Separate
  edits merge, and conflicting values require your choice. Source folders
  remain untouched.
- Schedule automatic backups with retention for scheduled captures. Change the
  interval, retention count, and Hidden photo unlock lifetime without restarting
  the daemon.
- Configure watched inboxes to apply existing tags and queue profile processing,
  such as OCR. Missing tags hold new imports until the tags exist. Processing
  requires current consent and runs only for versions imported while consent is
  active.
- Capture watched saves promptly with `capture_on_change = true` or
  `docbank push --watch --capture-on-change`. Exclude temporary file families
  with glob-based `exclude_patterns`. Prompt capture is optional and best
  effort.
- Follow vault changes with `docbank changes --follow --json`, HTTP, or MCP
  `list_changes`. Saved cursors resume after disconnects. Clients with expired
  cursors must rescan the vault.
- Gather question evidence with MCP `answer_question`, including matched
  passages and reasons search coverage is incomplete. The tool returns evidence
  for the caller to assess.
- Check answer figures against saved citations with MCP `check_answer`. The
  check recognizes equivalent date and currency spellings, but a match
  establishes only that the figure appears in cited text.
- Request consented reranking through MCP `search_documents` and receive its
  status and relevance scores.
- Connect clients using configuration printed by
  `docbank mcp config --client claude-code` or `--client codex`. The daemon also
  supports optional read-only MCP HTTP hosting with a separate bearer
  credential.
- Expose vault summaries, document lists, and search from embedded Go
  applications through `Vault.CallReadTool`, without starting a daemon. Calls
  require whole-vault access.
- Quote verified document passages into Kata issues and check later whether the
  source is unchanged, changed, or gone. MCP writes require
  `--allow-kata-writes`.
- Run Mistral OCR profiles through the daemon and create capability manifests
  with `docbank processing probe`.
- Process password-protected PDFs through Docling and Mistral using
  `[media].pdf_passwords_file`. The archived original stays encrypted. Docling
  jobs also accept selected PDF page ranges.

### Improvements

- Navigate Documents and Photos through a shared layout with preview, details,
  history, and tags together. Searches, Productions, Imports, and Trash open as
  pages with browser history support.
- Open links to an exact document version after sign-in, including versions
  beyond the newest 1,000 listed in history.
- Search vaults with more than 4,096 live files by meaning through the CLI,
  terminal browser, web app, and MCP filter searches.
- Run semantic and similar-document searches with shorter preparation delays and
  less memory use in large vaults. Semantic and hybrid searches also stop
  blocking imports while loading their indexes.
- Read documents faster through MCP in large vaults. In a measured 100,001-file
  vault, reading a 4 MiB PDF drops from 205.8 seconds to 0.95 seconds.
- Add files and import photos faster into large folders. Synthetic SQLite
  measurements reduce per-file add cost in a 100,000-file folder from 60 ms to
  0.04 ms.
- Add text files without repeating whole-vault text work. Publishing a 2 KB text
  file takes about 1.5 ms with CGO SQLite at both 1,000 and 10,000 text
  documents.
- Browse large folders and photo libraries faster. Load time for each photo page
  no longer grows with every photo already loaded.
- Move documents, assign heavily used tags, page through audit history, and
  empty trash faster in large vaults. Background storage cleanup also holds up
  other writes for less time.
- Build embeddings with less slowdown as completed work accumulates. Idle vaults
  skip repeated embedding discovery, and unchanged vaults avoid blocking writes
  during text-extraction checks at restart.
- Keep open photo views current after changes from other tabs, imports, workers,
  or the CLI while preserving selection, scroll position, and metadata drafts.
- Jump to a year or month in Library and albums while keeping the current search
  and filters. Date navigation requires capture-date sorting.
- Find commands in grouped `document`, `vault`, `email`, and `report` help. Help
  and errors provide clearer recovery steps.
- Hide archived documents whose watched source is known to be gone with
  `--source-present`, without deleting them.
- Reuse matching saved vectors after supported endpoint, timeout, or
  batch-policy changes. Grant consent and explicitly select documents under the
  updated profile.

### Bug fixes

- Preserve a watched document's history across unambiguous renames observed
  while the daemon runs. Watched folders also detect timestamp-preserving edits
  on filesystems with independent change times.
- Keep `push --watch` from rereading unchanged file contents on every scan. On
  filesystems whose change time follows modification time, same-size edits that
  restore modification time can remain undetected.
- Import more Fast Web View PDFs and PDFs saved by Word or Excel without false
  cross-reference errors. Some Fast Web View PDFs with large first-page tables
  remain unsupported.
- Avoid memory refusals caused by accumulated retired runtimes during multi-page
  native PDF reviews and redactions.
- Give `docbank push` up to five minutes to receive each committed upload
  receipt, preventing premature failures on slow or busy storage.
- Keep live daemons discoverable in containers and report a busy vault before
  attempting to start a second daemon from a sandbox.
- Stop canceled vault opens, database operations, and queued mutation waits when
  the caller gives up.
- Start web and HTTP MCP launchers despite mistakes in unrelated configuration
  sections. Daemon configuration failures identify the section and reason.
- Open double-tapped photos fitted to the screen on touch devices.
- Retry email publication release after temporary database lock contention
  clears.
- Direct Homebrew installations to `brew upgrade docbank` so self-update does
  not overwrite the package-managed binary.
- Avoid excessive memory allocation when decoding crafted VP8L images.

### Contributors

Thank you to [Marius van Niekerk (@mariusvniekerk)](https://github.com/mariusvniekerk),
[Rod Boev (@rodboev)](https://github.com/rodboev),
[@salmonumbrella](https://github.com/salmonumbrella), and
[Wes McKinney (@wesm)](https://github.com/wesm) for their contributions to v0.17.0.
See the [full contribution history](https://github.com/kenn-io/docbank/compare/v0.16.0...v0.17.0).

## [v0.16.0](https://github.com/kenn-io/docbank/releases/tag/v0.16.0) — 2026-10-23

Docbank 0.16.0 builds with Go 1.27.3, which stops trusting a small set of
intermediate certificates (CVE-2026-111943). Upgrade to get the fix; if you
build from source, use Go 1.27.3 or newer. Applications that embed Docbank must
change the import path from `go.kenn.io/docbank` to
`go.kenn.io/docbank/docbank`; the package name stays `docbank`.

### Upgrading

- The first open after upgrading from v0.15.1 or v0.15.2 rebuilds the vault
  database and keeps a `.schema-v29.bak` recovery copy beside it. Leave room for
  the extra copy.
- Backups made by 0.16.0 use metadata format v2 and cannot be restored by
  v0.15.x. Backups from earlier releases still restore on 0.16.0.
- After the upgrade, Docbank re-extracts source metadata, re-reads camera
  serials, and regenerates built-in photo previews once in the background. Burst
  stacks treat photos as having no camera serial until that finishes.
- If you run the optional Linux page runtime, rebuild `docbank-page-inspect` and
  update its `[page_runtime.inspector] sha256` pin for inspector protocol v2.
- If you run the GLM-OCR service, rebuild its image. Docbank 0.16.0 rejects the
  previous image's deployment fingerprint.
- Scripts that parse `hits` from `docbank search --json` should pass
  `--mode lexical`. With query-capable embeddings configured, plain search now
  returns the hybrid report.

### New features

- Add photos from the Photos view by picking a folder or files. The browser
  uploads them itself, so this works when signed in to a Docbank on another
  machine. RAW, JPEG, and XMP files that share a name in the same folder become
  one photo. To resume an interrupted import, choose Resume import in the same
  browser and pick the same files again.
- Open a photo in a viewer over the Library with Enter or a double-click. Step
  through results with the arrow keys or thumbnail rail, zoom in, read camera
  and exposure details, and view the verified original of JPEG, PNG, or WebP
  photos.
- Browse photos by year, month, or day in Timeline. `docbank photos timeline`
  prints per-day counts as JSON.
- Search photos by filename, camera, lens, location, caption, creator,
  copyright, rating, flag, and label. Filters show counts across every match,
  and RAW/JPEG pairs appear as one tile.
- Save a photo search as a smart set, then freeze its results into an album that
  keeps its photos when the search changes.
- Sort, rename, star, duplicate, and choose covers for albums in the web app.
  Add photos with the picker, by dragging onto an album, or with the `B` key,
  and remove them with Remove from album. Deleting an album keeps its photos in
  Library.
- Edit ratings, flags, color labels, captions, creator, copyright, rotation, and
  keywords for one photo or a selection, with undo. Each file in a RAW/JPEG pair
  keeps its own values, and unedited files take rating, flag, label, caption,
  creator, copyright, and rotation from imported XMP sidecars.
- Cull a Library or album full screen with P, X, and U for pick, reject, and
  unflagged. Progress survives a browser restart, and compare mode shows 2 to 8
  photos with linked zoom.
- Stack burst shots taken from the same import folder and camera within a 1 to
  30 second gap (default 2). In Cull, Keep current, Keep all, or Keep selected
  decides every frame in a stack at once, with one undo.
- Move rejected photos to trash after previewing them. Trash and restore keep
  RAW, JPEG, and sidecar files together, and trashed photos keep their album
  memberships.
- Hide photos behind a passcode. An unlock lasts five minutes, Hidden locks
  again when you switch tabs or close the page, and five wrong passcodes within
  a minute lock it for five minutes.
- Browse GPS-tagged photos on a map with numbered clusters, for the whole
  library or one album. Configure `[web.map_tiles]` to enable it; the daemon
  fetches tiles, so the provider's keyed URL never reaches the browser.
- Export the current view or a selection of up to 16 photos as JPEG or PNG in a
  verified ZIP. Choose quality, long edge, and whether to keep metadata; GPS
  removal is on by default.
- Copy photos into an empty folder on the daemon host for editing with
  `docbank photos checkout create`, by asset, album, year range, or `--all` with
  `--byte-limit`. `docbank photos checkout commit` saves edited copies as new
  versions, and `docbank photos checkout scan` previews the commit.
- Record face boxes, or mark a person as present in the whole photo. Faces link
  to the same people records documents use, and `person:` search finds matching
  photos and documents.
- Filter photos by measured quality with terms such as `brightness_min:0.4` and
  `color_blue_min:0.5`. Focus and blur scores measure only coarse contrast, and
  unscored photos match `unevaluated:true`.
- Archive a local folder into a Docbank vault on another machine with
  `docbank push`. Later runs upload only changed files as new versions, local
  deletions never delete archived copies, and `--watch` keeps pushing as files
  change.
- Sign in to the web app with the configured API key when Docbank runs behind an
  HTTPS proxy with `[web] public_origin` set. The key must be at least 32
  characters. Each browser tab gets its own session, which expires after 24
  hours by default (`[web] session_lifetime`), and `docbank web sessions` lists
  and revokes them.
- Run Docbank on a trusted container network with environment variables and
  mounted key files such as `DOCBANK_BIND_ADDR`, `DOCBANK_ALLOWED_HOSTS`, and
  `DOCBANK_API_KEY_FILE`. The MCP listener needs its own token from
  `DOCBANK_MCP_HTTP_TOKEN_FILE`, and Docbank still listens only on loopback by
  default.
- Redact native PDFs with `docbank redaction prepare`, `resolve`, and `render`,
  which writes a ZIP with `redacted.pdf`, `redacted.txt`, and `receipt.json`.
  Every page area Docbank cannot map to text must be masked. Redaction needs
  Linux amd64 with the page runtime configured and accepts PDFs up to 64 MiB and
  16 pages.
- Plain `docbank search` uses hybrid ranking automatically when query-capable
  embeddings are configured, and prints the reason if a hybrid attempt falls
  back to lexical search. `--agent` prints one line per hit, and `--fuzzy` adds
  filename and path matches with one typo.
- Convert PDFs, images, text files, and supported office documents through a
  configured Docling service with the existing plan, consent, and build
  commands.
- Index extracted document text, including Docling Markdown, with Voyage text
  embeddings for semantic and hybrid search.
- Import AAC and ALAC M4A recordings, with supplied transcripts and captions.
  WAV, MP3, and M4A uploads and supplied-transcript processing accept recordings
  up to 4 GiB; lower the limit with `[media].max_source_bytes`.
- Read a document's original bytes, up to 32 MiB, through MCP with
  `read_document_content`. Each read is tied to the version's size and SHA-256,
  so you can verify the assembled file.
- Reopen a saved quotation after the document changed with
  `resolve_text_citation`, and page through the surrounding Markdown with
  `get_text_outline` and `read_text_section`.
- Remove recovery points with `docbank backup forget` and reclaim storage with
  `backup prune`. `backup create` and `backup list` show what each snapshot
  contains, including photos, albums, and checkouts.
- Copy individual files out of a backup from embedded Go applications without
  restoring the vault, even after the original vault is gone.
- Free a live report slot with `docbank search-export release` or the MCP
  `release_report` tool, enabled with `docbank mcp --allow-report-writes`.
- Pause and resume photo imports, previews, and storage work from the Background
  jobs drawer or `docbank jobs`, and run 1 to 4 previews at once. Pauses persist
  across daemon restarts.
- Process an in-memory document through the `document/mistral` Go package with
  `PrepareMemory`, so decrypted PDFs never touch disk.

### Improvements

- Import locally, re-import with `--replace`, and run `docbank push` on up to 32
  files at a time; `--watch` still pushes one file at a time. In the project's
  Linux measurements, a new CLI import of 1,259 files went from about 31 seconds
  to about 6. Re-imports skip duplicates under 64 KiB (previously 4 KiB) without
  staging them.
- Restart the daemon faster: later restarts skip text that is already
  searchable. On vaults with older document versions or past extraction
  failures, restarts were about 4.7 times faster in the project's Linux
  measurement.
- Load duplicate pages, large-folder and content searches, document and
  collection lists, quality reports, tag lookups, trash, albums, and saved-query
  runs faster in large vaults.
- Place photos without a capture date in the grid, Timeline, and date filters at
  their file's earliest recorded modified time, labeled File modified.
- Hide groups with no values in the documents Refine sidebar.
- Find commands faster in `docbank --help`, which groups them by task, and in
  subcommand help, which now includes examples.
- See in the processing plan when Docbank will refuse to send a file to the
  provider. Starting that plan fails with a 422 error, and the web drawer
  disables consent.
- Turn off anonymous telemetry with `DO_NOT_TRACK=1`. CI runs and non-release
  builds send none, and usage reports count additions, searches, and explicit
  opens.
- Supplied-transcript and supplied-captions profiles accept 4 GiB recordings,
  which changes their profile identity. Earlier consent stops applying, queued
  work from before the upgrade fails, and earlier transcripts count as uncovered
  until reprocessed.
- Install Ubuntu's fixed CA package, pip 26.2.2, and certifi 2026.10.19 in the
  GLM-OCR image for the eMudhra fix.
- Print daemon error messages once in CLI output.

### Bug fixes

- Generate previews for photos with embedded color profiles, including
  Photoshop's Uncalibrated tag. Display P3 and Adobe RGB photos convert to sRGB.
- Preview JPEGs above 100 megapixels at one-eighth scale instead of failing, up
  to 1,000 megapixels for progressive and 200 for baseline JPEGs.
- Show PNG photos upright when they store rotation after the image data.
- Accept PDFs with harmless trailing data after `%%EOF`, and reject PDFs with a
  forged cross-reference pointer after a payload.
- Email, PDF export, and audit commands no longer fail intermittently when the
  daemon replies before the CLI finishes its ownership check.
- Windows commands no longer slow down as the lock registry grows.
- Clean up old search data after a backup restore or an upgrade from v0.15.0 or
  v0.15.1.
- Renewing consent within the same clock tick, or after the clock moves
  backward, starts a new job instead of reusing the old consent's job.
- Vault shutdown waits for canceled writes to roll back, so deleting a vault's
  files right after closing it no longer fails on Windows, and cached search
  results become unavailable before shutdown returns.
- Docling ASR applies the same network rule as Docling document conversion. With
  `trust_boundary = "operator_network"`, allowed networks must be loopback,
  private, or shared (including `100.64.0.0/10`); a config that allows a public
  network no longer starts and should switch to `hosted_provider` with HTTPS.

### Contributors

Thank you to [Marius van Niekerk (@mariusvniekerk)](https://github.com/mariusvniekerk),
[Rod Boev (@rodboev)](https://github.com/rodboev),
[@salmonumbrella](https://github.com/salmonumbrella), and
[Wes McKinney (@wesm)](https://github.com/wesm) for their contributions to v0.16.0.
See the [full contribution history](https://github.com/kenn-io/docbank/compare/v0.15.2...v0.16.0).

## [v0.15.2](https://github.com/kenn-io/docbank/releases/tag/v0.15.2) — 2026-10-09

### New features

- Search transcripts for exact recordings through `/api/v1/search`. When
  recordings share the same audio, matches identify the selected recording so
  callers open the right message. Removed or changed recordings no longer crowd
  out valid results. See [exact-recording search](agents/integration.md#search-transcripts-for-exact-recordings).
- Anonymous usage reporting now includes active session duration in four
  buckets: under 1 minute, 1 to 5 minutes, 5 to 30 minutes, and over 30 minutes.
  Time spent in background browser tabs does not count.

### Improvements

- Resolve nested document paths faster in CLI and HTTP requests.
- Load collection member pages faster, with larger gains for documents stored
  at the root.
- Expanded and reranked document searches spend less time checking result paths.
- Import identical content under different filenames faster while keeping the
  documents distinct.
- Follow a new [configuration recipe for optional EmbeddingGemma 2 text retrieval](configuration.md#optional-embeddinggemma-2-text-recipe)
  with a separately provisioned model service. Actual model inference remains
  untested.

### Bug fixes

- Open document stores created with v0.15.0 again after the v0.15.1 upgrade
  error. The upgrade keeps a `.schema-v28.bak` recovery copy and preserves
  existing processing consent and pending work. Upgrades from v0.12.0 through
  v0.14.0 also retain pending storage moves and cleanup records. See
  [released upgrades](architecture/storage.md#released-upgrades).
- Backup and restore read existing packed content larger than 512 MiB on 64-bit
  systems without rewriting it.
- Format inventory keeps metadata extraction marked as qualified when Docbank
  is built with a newer Go toolchain. Tested parsers no longer lose that status
  solely because the Go version changes.

### Contributors

Thank you to [Rod Boev (@rodboev)](https://github.com/rodboev),
[@salmonumbrella](https://github.com/salmonumbrella), and
[Wes McKinney (@wesm)](https://github.com/wesm) for their contributions to v0.15.2.
See the [full contribution history](https://github.com/kenn-io/docbank/compare/v0.15.1...v0.15.2).

## [v0.15.1](https://github.com/kenn-io/docbank/releases/tag/v0.15.1) — 2026-10-08

### New features

- Browse photos from the sidebar in a grid grouped by month or capture session.
  Select photos with clicks or touch checkboxes, adjust grid density, and keep
  your selection and scroll position when switching between Documents and Photos.
- Organize photos into albums through `docbank photos albums` and HTTP. Add
  selected photos or all photos matching a query, choose covers, star albums,
  and filter photos by album with `set:`. Removing photos from an album or
  deleting an album keeps the files.
- Match recording search results to the exact saved transcript after a
  replacement or retry. Transcript responses include optional IDs for the build
  and supplied input.

### Improvements

- Open collections and page through their files faster as your document store
  grows.
- Import new files faster with fewer disk waits.
- Re-import folders and repeat uploads faster for files smaller than 4 KiB under
  the default compression policy.
- Anonymous usage reporting counts each screen once per local document store
  per UTC day for each interface, including across restarts. The privacy dialog
  explains screen reporting in the browser and terminal UI.

### Bug fixes

- Restoring a backup keeps large originals compressed instead of leaving them
  uncompressed and inflating storage use. Existing backups need no conversion.
  Restore still requires temporary space for raw and compressed copies of each
  individual file.
- The public website loads its stylesheets and JavaScript without getting stuck
  in a redirect loop.

### Contributors

Thank you to [Rod Boev (@rodboev)](https://github.com/rodboev) and
[Wes McKinney (@wesm)](https://github.com/wesm) for their contributions to v0.15.1.
See the [full contribution history](https://github.com/kenn-io/docbank/compare/v0.15.0...v0.15.1).

## [v0.15.0](https://github.com/kenn-io/docbank/releases/tag/v0.15.0) — 2026-10-05

### New features

- Process selected document versions from the web app, TUI, CLI, HTTP API, or
  embedded Go API. Review what providers receive before granting consent, follow
  job progress, and read verified renditions, the extracted Markdown DocBank
  retains. Restored vaults require fresh consent for network processing.
- Inspect processing coverage and retained text without starting work. Use
  `docbank processing coverage` for an exact version and
  `docbank rendition window` to read text in bounded sections.
- Resolve saved citations to the exact retained text through HTTP or embedded
  Go. Reads refuse unavailable or mismatched references instead of substituting
  newer text.
- Search by meaning from the web app and TUI with a configured embedding
  service. Optional ZeroEntropy or Cohere reranking reorders results using
  disclosed excerpts. Find similar documents using stored embeddings without a
  provider call.
- Save complete queries and reusable highlight sets, validate field and Boolean
  expressions, and browse frozen query results. Rows, counts, and facets stay
  fixed while documents change.
- Select document ranges, apply tags to a selection atomically, and export
  checked rows as CSV. Keyboard shortcuts support browsing, selection, and tag
  assignment.
- Preview and export exact document versions as verified ZIP bundles. The web
  app supports selections, pages, and frozen queries; CLI and MCP exports
  support up to 1,000 selected originals, including historical versions.
  Explicitly release completed jobs to free export slots.
- Recover saved export plans and inspect missing outputs through CLI and MCP.
  Existing plans remain available without creating another preview.
- Create dated search-count reports for all documents, import collections, or
  exact selected versions. Review ambiguous dates and download CSV results with
  a frozen evidence ZIP. CLI and MCP support report inspection, history, and
  download; live reports expire after 30 minutes.
- Preflight and import load-file packages, which pair document files with review
  metadata and page maps. Directory and ZIP imports preserve supplied text,
  labels, family relationships, and custodian claims.
- Export frozen document selections as DAT packages with PDFs or images, or CSV
  packages with native files. Selected-page exports retain their original
  source-page numbers.
- Publish selected pages as Bates-stamped PDFs with sequential page labels.
  Preview labels before reserving a range, and download output checked against
  the selected pages. Abandoned numbers remain unavailable for reuse.
- Import MBOX and Google Takeout ZIP archives as individual emails with
  attachments as child documents. Interrupted imports resume after the last
  saved message, and repeated messages remain separate occurrences.
- Read archived email in the web inspector with decoded or raw headers and HTML
  or plain-text bodies. Follow attachments and parent messages at their exact
  versions, including nested emails.
- Retain email PDFs with headers, full body text, inline images, and attachment
  inventories. Rendering requires opt-in Linux setup; retained PDFs remain
  downloadable after restore and on macOS or Windows. Batch exports include
  retained PDFs and attachment occurrences.
- Retain supplied WAV and MP3 recordings, import transcripts, or transcribe
  audio through configured Docling services. Read exact-version transcripts with
  speaker labels and timing, and receive matched recording intervals in search
  results.
- Associate manually imported recordings with remote references. DocBank
  recognizes Cap Cloud, registered self-hosted Cap, and Loom links; automatic
  acquisition remains unavailable. Loom imports accept exported MP4 and SRT
  files. Check a recording-link submission by operation ID without resending its
  private link.
- Group matching RAW, JPEG, and XMP files as one photo during import. Ambiguous
  groups remain available for manual pairing. Browse photos by camera, lens,
  ISO, capture date, GPS, kind, or asset ID, with RAW/JPEG pairs shown once.
- Read photo and video metadata from exact originals, including supported camera
  RAW formats and large JPEG, TIFF, and MP4 files. Photo place-name lookup runs
  offline. Embedded applications can request retained previews at 512px, 2560px,
  or 4096px for supported formats.
- Create, rename, retire, merge, and split people through CLI and API, and read
  person records through MCP. Backups preserve people, custodian information,
  and decisions; restore rebuilds document–person links.
- Create, verify, restore, and clean up backups from embedded Go applications
  without a daemon. Include application-owned recovery files in the same
  snapshot, restore after losing the original vault, and select the SQLite
  driver.
- Back up and restore objects larger than 4 GiB, including embedded recovery
  files. New large-object snapshots require reader version 5; recovery files
  over 64 MiB require reader version 6. Upgrade shared repository readers before
  creating those snapshots.
- Choose import files with include and exclude glob patterns. Use
  `docbank add --replace` to update an existing document's history. Existing `--exclude`
  values now use glob matching.
- Inspect locally extracted source metadata and available MD5 fingerprints
  through document details. HTTP and embedded Go callers can append or correct
  provenance after import. Embedded callers can also make content replacement
  conditional on the revision they read.
- Connect local agents with `docbank mcp` to browse, search, and read exact
  versions through the daemon. Processing, report, export, and package writes
  require their respective opt-in flags.
- Extract EPUB text locally in the daemon. Go integrations also gain local and
  hosted extraction providers and embedding adapters for OpenAI, Cohere, Gemini,
  ZeroEntropy, and operator-run compatible services. Availability depends on the
  interface and configured provider.
- Process additional formats through Mistral in Go applications, including PPTX,
  fourteen text formats, and Office files converted locally to PDF. Replace v3
  capability manifests with freshly probed v4 manifests before processing any
  format. Text uploads use byte limits without a pre-upload page or spending
  bound.
- Verify Msgvault transfer directories, ZIPs, and legacy JSONL exports locally
  with `docbank transfer verify`.

### Improvements

- Navigate the web app through a labeled sidebar, clickable folder breadcrumbs,
  and a slide-out menu on narrow screens. File icons and readable type names
  replace raw media types in the list.
- Find related tags under shared slash-separated prefixes. Tags keep consistent
  colors across the catalog, filters, and assignments, including after renaming.
- Import large directories and upload batches faster, without imports slowing
  progressively as sibling counts grow. CLI commands also start faster.
- Search large filename sets and return large result pages faster. HTTP and
  embedded Go callers can set `content_first` to place document and transcript
  matches ahead of filename-only matches.
- Browse large directories and heavily used tags faster. Document details,
  downloads, vault information, and storage reports also take less time.
- Inspect format capabilities with `docbank formats`, including distinctions
  between recognition, retention, extraction, and provider qualification. On
  macOS, import preflight counts cloud placeholders and failed downloads explain
  how to make files available locally.
- Open vaults when the account home is unwritable by setting `DOCBANK_LOCK_DIR`
  to a writable absolute directory. Processes accessing overlapping vaults must
  share that setting.
- Report anonymous daemon activity and web app opens by default. Events exclude
  document content, filenames, paths, tags, and searches. Set
  `DOCBANK_TELEMETRY_ENABLED=0` and restart the daemon to opt out.
- Refuse private-file writes on Unix locations where DocBank cannot verify
  private permissions, including NFS and FUSE mounts. This affects restored
  configuration and web launch files.

### Bug fixes

- Identify JPEGs from their contents even when a Windows registry change assigns
  the `.jpg` extension the wrong type. YAML and TeX files also count as
  searchable text. Already stored files retain their existing types.
- Keep exclusively held files pending in Windows watched folders until they
  become readable, then wait for a fresh settle window. Retry when a checked
  file changes into a directory before opening.
- Keep `docbank info` and `docbank storage status` readable when packing removes
  loose files during a status scan.

### Contributors

Thank you to [Joi Ito (@Joi)](https://github.com/Joi),
[Marius van Niekerk (@mariusvniekerk)](https://github.com/mariusvniekerk),
[Rod Boev (@rodboev)](https://github.com/rodboev),
[@salmonumbrella](https://github.com/salmonumbrella), and
[Wes McKinney (@wesm)](https://github.com/wesm) for their contributions to v0.15.0.

See the [full release contribution history](https://github.com/kenn-io/docbank/compare/v0.14.0...v0.15.0).

## [v0.14.0](https://github.com/kenn-io/docbank/releases/tag/v0.14.0) — 2026-08-23

### New features

- Add reusable embedding plans for Go applications.

### Improvements

- Adopt Go 1.27 and JSON v2, including the CI lint toolchain.
- Probe interleaved documents per format and mixed batches.
- Add media detection and fail-closed Voyage multimodal embedding contracts.
- Expose Mistral integration contracts.

## [v0.13.0](https://github.com/kenn-io/docbank/tree/v0.13.0) — 2026-08-18

### New features

- Add storage-neutral Go packages for deterministic document normalization,
  including normalized units, headings, spans, chunks, and checksums.
- Add bounded Mistral OCR processing with format detection, private staging,
  capability manifests, authenticated probes, retry handling, and fail-closed
  upload authorization.

### Breaking changes

- Move the public SQLite driver imports from `go.kenn.io/docbank/pkg/sqlite`
  to `go.kenn.io/docbank/sqlite`, including the `mattn` and `modernc`
  subpackages. Embedded applications must update these imports when upgrading;
  driver APIs and behavior are unchanged.

## [v0.12.0](https://github.com/kenn-io/docbank/tree/v0.12.0) — 2026-08-01

### New features

- Add verified multi-store storage with configurable local filesystem and
  S3-compatible blob placement.
- Upload new documents and download current or retained historical versions
  through the web application with integrity verification.
- Inspect document history, provenance, permanent audit records, background
  jobs, backups, and physical storage in the web application.
- Browse tags, assign them to documents, and manage tag definitions in the web
  application.
- Manage recoverable trash in the web application and TUI.
- Inspect tags, background jobs, backups, and physical storage in the TUI.

### Improvements

- Report packed storage left behind after a restore so operators can see what
  still awaits reclamation.

## [v0.11.0](https://github.com/kenn-io/docbank/tree/v0.11.0) — 2026-07-23

### New features

- Open and browse a vault in a local web application.
- Explore documents and audited history in a read-only analytical TUI.
- Schedule bounded automatic vault packing.
- Manage multiple permanent audit scopes.
- Inspect nodes, create virtual directories, and download documents from the
  CLI.
- View document provenance through the CLI and embedded Go API.
- Search by directory, tag, media type, and modification time.
- Access physical write receipts through the embedded Go API.

### Improvements

- Reset vaults fail closed when storage safety cannot be confirmed.
- Record shared tag changes across all applicable audit scopes.
- Report effective watched-inbox status.
- Delay watched-file ingestion until files are old enough to be stable.
- Publish verified downloads atomically without leaving partial files.
- Report maintenance lock contention immediately.
- Display concise human-readable timestamps.

## [v0.10.1](https://github.com/kenn-io/docbank/tree/v0.10.1) — 2026-07-22

### New features

- Browse permanent audit history across an entire scope.
- Reorganize multiple documents atomically, so every move succeeds or none do.
- View the currently selected vault with `docbank info`.

### Improvements

- Show physical byte totals in the loose-blob packing backlog.
- Preserve operator-approved Markdown in annotated release tags and make
  release creation an explicit, human-reviewed workflow.

## [v0.10.0](https://github.com/kenn-io/docbank/tree/v0.10.0) — 2026-07-21

### New features

- Add bounded embedded APIs for document ingestion, retrieval, traversal, and
  maintenance.
- Add immutable embedded content-addressed storage APIs.
- Accept stable node IDs as reusable CLI selectors across document operations.

### Improvements

- Compress worthwhile new loose blobs while preserving their logical SHA-256
  identities and verified-read contract.
- Bound `tree` output and report truncation so large vaults remain manageable
  for people and agents.

## [v0.9.0](https://github.com/kenn-io/docbank/tree/v0.9.0) — 2026-07-19

### New features

- Search inside verified UTF-8 plain text, Markdown, JSON, and JSONL content,
  not only document names and metadata.

### Project changes

- License Docbank under the Apache License 2.0.
- Establish v0.9.0 as the first released storage-compatibility boundary.

## [v0.8.1](https://github.com/kenn-io/docbank/tree/v0.8.1) — 2026-07-19

- Publish a patch-level conformance-bootstrap release from the same source as
  v0.8.0. This gave updater checks two releases that both implement
  `docbank version`, allowing the complete update path to be exercised.

## [v0.8.0](https://github.com/kenn-io/docbank/tree/v0.8.0) — 2026-07-19

- Make CLI and daemon version reporting explicit and consistent through
  `docbank version`, `docbank daemon version`, and compatible-daemon checks.

## [v0.7.0](https://github.com/kenn-io/docbank/tree/v0.7.0) — 2026-07-19

- Automatically ingest stable regular files from configured watched inboxes.
- Preserve source identity without modifying the watched files, and append
  later byte changes as immutable versions of the same document.
- Expose watcher lifecycle and failures through supervised daemon jobs.

## [v0.6.0](https://github.com/kenn-io/docbank/tree/v0.6.0) — 2026-07-19

### Permanent audited history

- Permanently enroll a directory tree in auditing with a preview-first,
  acknowledged workflow.
- Record and browse audited filesystem ingest, content replacement and revert,
  moves and renames, trash and restore, and tag creation, assignment, rename,
  and deletion.
- Independently replay protected authority with `docbank audit verify` and
  prove that current chains extend a separately recorded evidence report.
- Preserve and validate audited history through backup, JSONL export, and
  restore.

### Automation

- Return structured receipts for virtual-tree mutations and typed JSON from
  established read commands.
- Publish stable CLI exit codes for usage errors, missing objects, stale state,
  busy resources, and integrity findings.

## [v0.5.0](https://github.com/kenn-io/docbank/tree/v0.5.0) — 2026-07-17

- Expose the embedded Go API directly from the module root.
- Create audit authority through production enrollment.
- Record audited content replacements and inherited audited node creation.
- Classify unavailable embedded content separately during verification, and
  report missing or size-mismatched bytes as `ErrContentUnavailable`.

## [v0.4.0](https://github.com/kenn-io/docbank/tree/v0.4.0) — 2026-07-17

- Page immutable content history and open any historical version through the
  embedded API's verified-read contract.
- Persist the initial audit enrollment authority for durable integrity
  verification.
- Support portable JSON representations of audit authority.
- Stabilize provenance as audit authority with canonical record shapes and
  deterministic collection ordering.

## [v0.3.0](https://github.com/kenn-io/docbank/tree/v0.3.0) — 2026-07-16

### Document workflows

- Edit documents interactively with verified, versioned content replacement.
- List, replace, revert, and explicitly prune immutable content versions.
- Add, remove, list, and use stable user-facing tags.
- Find documents by authoritative content hash.
- Preflight large imports without opening content, stream ingest progress, and
  honor explicitly named cloud-storage roots.

### Embedded and daemon operation

- Embed independently rooted vaults in Go applications with selectable SQLite
  drivers, packing, and bounded child traversal.
- Preserve stable vault and document identities across ingest and metadata
  operations.
- Supervise daemon background jobs and expose their current state.

## [v0.2.1](https://github.com/kenn-io/docbank/tree/v0.2.1) — 2026-07-13

This recovery release carried the v0.2.0 capabilities through a validated
six-platform release build after v0.2.0's tag did not produce a published
GitHub release.

- Create, list, verify, and restore incremental backups with portable JSONL
  metadata.
- Inspect packed storage, pack loose objects, reclaim sparse packs, and recover
  safely from interrupted pack retirement.
- Upload remote content with digest checks and verify content identity over
  HTTP.
- Run the complete Docbank CLI and daemon lifecycle natively on Windows.
- Stream verified loose and packed content within separate resource limits.
- Install checksum-verified archives on Linux, macOS, and Windows, on both
  amd64 and arm64.
- Validate all release builders before tagging and allow a recovery release to
  span an intervening unpublished tag.

## [v0.2.0](https://github.com/kenn-io/docbank/tree/v0.2.0) — 2026-07-13

### Backup and packed storage

- Create daemon-owned incremental snapshots with authoritative JSONL metadata.
- Verify backup repositories and restore through a confined, exclusive
  recovery workflow.
- Inspect packed storage, pack loose objects, and reclaim sparse packs with
  explicit maintenance commands.
- Preserve recoverability when an obsolete pack cannot be retired immediately.

### Portable clients and releases

- Upload remote content with digest checking and retrieve content through
  verifiable, bounded streaming reads.
- Run the complete daemon, CLI, lock, backup, restore, and self-update lifecycle
  with native Windows behavior.
- Build precompiled archives and installers for Linux, macOS, and Windows on
  amd64 and arm64.

## [v0.1.0](https://github.com/kenn-io/docbank/tree/v0.1.0) — 2026-07-09

### Core vault

- Store documents in a virtual SQLite/FTS5 tree backed by a durable
  content-addressed blob store.
- Import directory trees idempotently, preserve provenance, and suffix genuine
  filename collisions without modifying source files.
- Browse, search, move, trash, restore, empty trash, garbage-collect, and
  verify documents from the CLI.
- Keep permanent deletion explicit: `trash empty` and `gc` preview unless the
  operator authorizes the mutation.

### Daemon-first operation

- Run every standalone CLI data command through an auto-started,
  authenticated, loopback-only daemon rather than opening the vault directly.
- Expose the versioned HTTP API for tree, content, search, ingest, mutation,
  reclamation, and verification workflows.
- Coordinate daemon discovery, idle shutdown, and exclusive vault ownership.
- Configure server and web behavior in `config.toml`, generate an offline
  OpenAPI document, and self-update from verified GitHub releases.
- Bound search with `--limit` and report when additional matches exist.
- Publish Linux amd64/arm64 and macOS arm64 archives with SHA-256 checksums.
